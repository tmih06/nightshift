package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type runtimeBundle struct {
	file   *os.File
	size   int64
	mtime  time.Time
	digest string
}

func openRuntimeBundle(path string) (*runtimeBundle, error) {
	file, err := os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return nil, fmt.Errorf("open runtime bundle: %w", err)
	}
	bundle, err := inspectBundle(file)
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return bundle, nil
}

func inspectBundle(file *os.File) (*runtimeBundle, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat runtime bundle: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, errors.New("runtime bundle must be a nonempty regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(file, 0, info.Size())); err != nil {
		return nil, fmt.Errorf("read runtime bundle: %w", err)
	}
	return &runtimeBundle{file: file, size: info.Size(), mtime: info.ModTime(), digest: hex.EncodeToString(h.Sum(nil))}, nil
}

func (b *runtimeBundle) handler() http.Handler {
	if b == nil {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != b.digest {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("ETag", `"`+b.digest+`"`)
		http.ServeContent(w, r, "runtime.tgz", b.mtime, io.NewSectionReader(b.file, 0, b.size))
	})
}

func (b *runtimeBundle) close() error {
	if b != nil {
		if err := b.file.Close(); err != nil {
			return fmt.Errorf("close runtime bundle: %w", err)
		}
	}
	return nil
}
