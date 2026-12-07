// Package jwks verifies account tokens using the issuer's published Ed25519 keys.
package jwks

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

type keySet = map[string]ed25519.PublicKey

type fetchResult struct {
	ready chan struct{}
	keys  keySet
	err   error
}

type Cache struct {
	url          string
	lifetime     time.Duration
	reuseOnError time.Duration
	mu           sync.Mutex
	keys         keySet
	success      time.Time
	attempt      time.Time
	active       *fetchResult
}

func NewCache(endpoint string, lifetime, reuseOnError time.Duration) *Cache {
	return &Cache{url: endpoint, lifetime: lifetime, reuseOnError: reuseOnError}
}

func (c *Cache) Keys(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	return c.load(ctx, false)
}

func (c *Cache) load(ctx context.Context, rotated bool) (keySet, error) {
	c.mu.Lock()
	request := c.active
	switch {
	case !rotated && len(c.keys) != 0 && time.Since(c.success) < c.lifetime:
		keys := c.keys
		c.mu.Unlock()
		return keys, nil
	case request != nil:
		// Join the outstanding request, even if this caller saw a new kid.
	case rotated && time.Since(c.attempt) < 30*time.Second:
		keys := c.keys
		c.mu.Unlock()
		return keys, nil
	default:
		request = &fetchResult{ready: make(chan struct{})}
		c.active, c.attempt = request, time.Now()
		go c.update(context.WithoutCancel(ctx), request)
	}
	c.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-request.ready:
		return request.keys, request.err
	}
}

func (c *Cache) update(parent context.Context, result *fetchResult) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	keys, err := readKeys(ctx, c.url)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err == nil:
		c.keys, c.success = keys, time.Now()
	case len(c.keys) != 0 && time.Since(c.success) < c.reuseOnError:
		keys, err = c.keys, nil
	}
	result.keys, result.err = keys, err
	c.active = nil
	close(result.ready)
}

func readKeys(ctx context.Context, endpoint string) (keySet, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("key server HTTP %d", resp.StatusCode)
	}
	var document struct {
		Keys []struct{ Kty, Crv, Kid, Use, Alg, X string }
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&document); err != nil {
		return nil, err
	}
	set := make(keySet)
	for _, entry := range document.Keys {
		if entry.Kty == "OKP" && entry.Crv == "Ed25519" {
			key, err := base64.RawURLEncoding.DecodeString(entry.X)
			if err == nil && len(key) == ed25519.PublicKeySize {
				set[entry.Kid] = ed25519.PublicKey(key)
			}
		}
	}
	return set, nil
}
