// Package teambackup defines the archive shared by the live daemon and ws-pack.
package teambackup

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

type Roots struct {
	Workspace string
	Home      string
}

func Pack(w io.Writer, roots Roots) error {
	compressed, err := zstd.NewWriter(w, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	archive := tar.NewWriter(compressed)
	copyErr := packRoot(archive, "workspace", roots.Workspace)
	if copyErr == nil {
		copyErr = packRoot(archive, "home", roots.Home)
	}
	return errors.Join(copyErr, archive.Close(), compressed.Close())
}

func packRoot(archive *tar.Writer, prefix, directory string) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if name == "lost+found" && entry != nil && entry.IsDir() {
			return fs.SkipDir
		}
		if errors.Is(walkErr, fs.ErrNotExist) && name != "." {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		osName := filepath.FromSlash(name)
		info, err := root.Lstat(osName)
		if errors.Is(err, fs.ErrNotExist) && name != "." {
			return nil
		}
		if err != nil {
			return err
		}
		switch mode := info.Mode(); {
		case info.IsDir():
		case mode.IsRegular():
			return packRegular(archive, root, osName, path.Join(prefix, name), info)
		default:
			return nil
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = path.Join(prefix, name)
		return archive.WriteHeader(header)
	})
}

func packRegular(archive *tar.Writer, root *os.Root, name, archiveName string, original fs.FileInfo) error {
	file, err := root.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, original) {
		return nil
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = archiveName
	if err := archive.WriteHeader(header); err != nil {
		return err
	}
	_, err = io.CopyN(archive, file, header.Size)
	return err
}

func Unpack(r io.Reader, roots Roots) error {
	decompressed, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(32<<20))
	if err != nil {
		return err
	}
	defer decompressed.Close()
	workspace, err := os.OpenRoot(roots.Workspace)
	if err != nil {
		return err
	}
	defer workspace.Close()
	home, err := os.OpenRoot(roots.Home)
	if err != nil {
		return err
	}
	defer home.Close()

	directories := []restoredDirectory{}
	top := map[string]*os.Root{"workspace": workspace, "home": home}
	seenRoots := make(map[string]bool, len(top))
	archive := tar.NewReader(decompressed)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(header.Name, "/")
		prefix, relative, nested := strings.Cut(name, "/")
		root := top[prefix]
		if root == nil || !fs.ValidPath(name) || strings.Contains(name, "\\") {
			return fmt.Errorf("invalid workspace archive path %q", header.Name)
		}
		if !nested {
			if seenRoots[prefix] || header.Typeflag != tar.TypeDir {
				return fmt.Errorf("invalid workspace archive root %q", prefix)
			}
			seenRoots[prefix] = true
			continue
		}
		if !seenRoots[prefix] || relative == "lost+found" || strings.HasPrefix(relative, "lost+found/") {
			return fmt.Errorf("invalid workspace archive member %q", header.Name)
		}
		if err := unpackEntry(root, filepath.FromSlash(relative), header, archive, &directories); err != nil {
			return fmt.Errorf("restore %q: %w", header.Name, err)
		}
	}
	if len(seenRoots) != len(top) {
		return errors.New("workspace archive did not contain both roots")
	}
	if _, err := io.Copy(io.Discard, decompressed); err != nil {
		return err
	}
	for i := len(directories) - 1; i >= 0; i-- {
		dir := directories[i]
		if err := dir.root.Chmod(dir.name, dir.mode); err != nil {
			return err
		}
		if !dir.modified.IsZero() {
			if err := dir.root.Chtimes(dir.name, dir.modified, dir.modified); err != nil {
				return err
			}
		}
	}
	return nil
}

type restoredDirectory struct {
	root     *os.Root
	name     string
	mode     os.FileMode
	modified time.Time
}

func unpackEntry(root *os.Root, name string, header *tar.Header, r io.Reader, directories *[]restoredDirectory) error {
	for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("archive parent must be a directory")
		}
	}
	mode := os.FileMode(header.Mode).Perm()
	switch header.Typeflag {
	case tar.TypeDir:
		if err := root.Mkdir(name, 0700); err != nil {
			return err
		}
		*directories = append(*directories, restoredDirectory{root, name, mode, header.ModTime})
	case tar.TypeReg:
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		_, err = io.CopyN(file, r, header.Size)
		if err = errors.Join(err, file.Chmod(mode), file.Close()); err != nil {
			return err
		}
		if !header.ModTime.IsZero() {
			return root.Chtimes(name, header.ModTime, header.ModTime)
		}
	default:
		return errors.New("unsupported workspace archive entry type")
	}
	return nil
}
