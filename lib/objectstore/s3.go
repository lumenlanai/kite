package objectstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/lumenlanai/kite/ext"
)

type S3Options struct {
	Endpoint        string
	Bucket          string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	PathStyle       bool
	Secure          bool
}

type S3 struct {
	client *minio.Client
	bucket string
}

func NewS3(options S3Options) (*S3, error) {
	if options.Endpoint == "" || strings.Contains(options.Endpoint, "://") || options.Bucket == "" ||
		options.AccessKeyID == "" || options.SecretAccessKey == "" {
		return nil, errors.New("incomplete S3 object storage configuration")
	}
	lookup := minio.BucketLookupDNS
	if options.PathStyle {
		lookup = minio.BucketLookupPath
	}
	client, err := minio.New(options.Endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(options.AccessKeyID, options.SecretAccessKey, ""),
		Secure:       options.Secure,
		Region:       options.Region,
		BucketLookup: lookup,
		MaxRetries:   1,
	})
	if err != nil {
		return nil, errors.New("invalid S3 object storage configuration")
	}
	return &S3{client: client, bucket: options.Bucket}, nil
}

func (s *S3) Backend() string { return "s3" }

func (s *S3) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if !validObjectKey(key) {
		return errObjectKey
	}
	_, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{
		ContentType: contentType,
	})
	return err
}

func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	if !validObjectKey(key) {
		return nil, errObjectKey
	}
	object, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, s3ReadError(err)
	}
	defer object.Close()
	body, err := io.ReadAll(object)
	return body, s3ReadError(err)
}

func s3ReadError(err error) error {
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return ext.ErrObjectNotFound
	}
	return err
}

func (s *S3) Delete(ctx context.Context, key string) error {
	if !validObjectKey(key) {
		return errObjectKey
	}
	err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return nil
	}
	return err
}

func (s *S3) List(ctx context.Context, prefix, after string, limit int) ([]ext.ObjectInfo, string, error) {
	if !validObjectList(prefix, after, limit) {
		return nil, "", errObjectKey
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	items := make([]ext.ObjectInfo, 0, limit+1)
	for entry := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{
		Prefix: prefix, StartAfter: after, Recursive: true, MaxKeys: limit + 1,
	}) {
		if entry.Err != nil {
			return nil, "", entry.Err
		}
		if entry.Key <= after {
			continue
		}
		items = append(items, ext.ObjectInfo{Key: entry.Key, Size: entry.Size, ModTime: entry.LastModified})
		if len(items) > limit {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	return objectPage(items, limit)
}
