package acpworker

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// The worker's files are named by flags, so each is opened through a Root on
// its own directory, which cannot be led out of it.

func inDir[T any](path string, use func(root *os.Root, name string) (T, error)) (out T, err error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return out, fmt.Errorf("open %s: %w", filepath.Dir(path), err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	return use(root, filepath.Base(path))
}

func readFile(path string) ([]byte, error) {
	return inDir(path, func(root *os.Root, name string) ([]byte, error) {
		raw, err := root.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		return raw, nil
	})
}

func openFile(path string, flag int) (*os.File, error) {
	return inDir(path, func(root *os.Root, name string) (*os.File, error) {
		f, err := root.OpenFile(name, flag, fileMode)
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", name, err)
		}
		return f, nil
	})
}

func renameFile(from, to string) error {
	_, err := inDir(to, func(root *os.Root, name string) (struct{}, error) {
		if err := root.Rename(filepath.Base(from), name); err != nil {
			return struct{}{}, fmt.Errorf("replace %s: %w", name, err)
		}
		return struct{}{}, nil
	})
	return err
}

// readTail is what a file holds after offset, at most limit bytes of it, and
// the offset it really began at: a file shorter than offset was truncated, and
// is read from its start.
func readTail(path string, offset, limit int64) (data []byte, start int64, err error) {
	f, err := openFile(path, os.O_RDONLY)
	if err != nil {
		return nil, offset, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, offset, fmt.Errorf("stat %s: %w", path, err)
	}
	if info.Size() < offset {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, offset, fmt.Errorf("seek %s: %w", path, err)
	}
	data, err = io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, offset, fmt.Errorf("read %s: %w", path, err)
	}
	return data, offset, nil
}
