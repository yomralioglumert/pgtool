package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/yomralioglumert/pgtool/internal/config"
)

type object struct {
	Key  string
	Size int64
}

// storage keeps backup files. Put must not leave a visible object behind when
// r returns an error, so a failed dump never looks like a backup.
type storage interface {
	Put(ctx context.Context, key string, r io.Reader, sizeHint int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	List(ctx context.Context, prefix string) ([]object, error)
	Delete(ctx context.Context, key string) error
}

func openStorage(s config.Storage) (storage, error) {
	switch s.Type {
	case "local":
		p, err := config.Expand(s.Path)
		if err != nil {
			return nil, err
		}
		if p == "~" || strings.HasPrefix(p, "~/") {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			p = filepath.Join(home, p[1:])
		}
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("local storage path must be absolute, got %q", p)
		}
		return localStorage{p}, nil
	case "s3":
		return newS3(s)
	}
	return nil, fmt.Errorf("unknown storage type %q", s.Type)
}

type localStorage struct{ root string }

func (l localStorage) path(key string) string { return filepath.Join(l.root, filepath.FromSlash(key)) }

func (l localStorage) Put(ctx context.Context, key string, r io.Reader, _ int64) error {
	p := l.path(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".partial-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, r)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

func (l localStorage) Get(_ context.Context, key string) (io.ReadCloser, error) {
	return os.Open(l.path(key))
}

func (l localStorage) List(_ context.Context, prefix string) ([]object, error) {
	es, err := os.ReadDir(l.path(prefix))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []object
	for _, e := range es {
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		out = append(out, object{prefix + e.Name(), fi.Size()})
	}
	return out, nil
}

func (l localStorage) Delete(_ context.Context, key string) error { return os.Remove(l.path(key)) }
