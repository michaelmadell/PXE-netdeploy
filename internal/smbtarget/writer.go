package smbtarget

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/michaelmadell/pxe-netdeploy/internal/smbclient"
	"github.com/michaelmadell/pxe-netdeploy/internal/store"
)

// Writer abstracts writing and reading files on an SMB target, whether via a
// host-local filesystem path or remotely over SMB2/3. All paths are
// '/'-separated and relative to the target root.
type Writer interface {
	MkdirAll(p string) error
	Create(p string) (io.WriteCloser, error)
	Open(p string) (io.ReadCloser, error)
	Rename(from, to string) error
	Remove(p string) error
	RemoveAll(p string) error
	ReadDir(p string) ([]smbclient.Entry, error)
	Close() error
}

// openWriter opens a Writer for target t. If t.LocalPath is set, it writes
// directly to the local directory; otherwise it dials t.UNCPath over SMB2/3
// using writeCred. When mustExist is true, a missing local directory fails
// instead of being created.
func openWriter(ctx context.Context, t store.SmbTarget, writeCred *smbclient.Credential, mustExist bool) (Writer, error) {
	if t.LocalPath != nil && *t.LocalPath != "" {
		lp := *t.LocalPath
		if !filepath.IsAbs(lp) {
			return nil, fmt.Errorf("smbtarget: local path %q is not an absolute path", lp)
		}
		if mustExist {
			fi, err := os.Stat(lp)
			if err != nil {
				return nil, fmt.Errorf("smbtarget: local path %q: %w", lp, err)
			}
			if !fi.IsDir() {
				return nil, fmt.Errorf("smbtarget: local path %q is not a directory", lp)
			}
		} else {
			if err := os.MkdirAll(lp, 0o755); err != nil {
				return nil, fmt.Errorf("smbtarget: local path %q: %w", lp, err)
			}
		}
		return localWriter(lp), nil
	}
	sh, err := smbclient.Dial(ctx, t.UNCPath, writeCred)
	if err != nil {
		return nil, fmt.Errorf("smbtarget: %w", err)
	}
	if !mustExist && sh.Sub() != "" {
		if err := sh.MkdirAll(""); err != nil {
			_ = sh.Close()
			return nil, fmt.Errorf("smbtarget: create %s: %w", sh, err)
		}
	}
	return sh, nil
}

type localWriter string

func (w localWriter) abs(p string) string {
	return filepath.Join(string(w), filepath.FromSlash(p))
}

func (w localWriter) MkdirAll(p string) error {
	return os.MkdirAll(w.abs(p), 0o755)
}

func (w localWriter) Create(p string) (io.WriteCloser, error) {
	return os.OpenFile(w.abs(p), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
}

func (w localWriter) Open(p string) (io.ReadCloser, error) {
	return os.Open(w.abs(p))
}

func (w localWriter) Rename(from, to string) error {
	return os.Rename(w.abs(from), w.abs(to))
}

func (w localWriter) Remove(p string) error {
	return os.Remove(w.abs(p))
}

func (w localWriter) RemoveAll(p string) error {
	return os.RemoveAll(w.abs(p))
}

func (w localWriter) ReadDir(p string) ([]smbclient.Entry, error) {
	es, err := os.ReadDir(w.abs(p))
	if err != nil {
		return nil, err
	}
	out := make([]smbclient.Entry, 0, len(es))
	for _, e := range es {
		var size int64
		if !e.IsDir() {
			if fi, err := e.Info(); err == nil {
				size = fi.Size()
			}
		}
		out = append(out, smbclient.Entry{Name: e.Name(), Dir: e.IsDir(), Size: size})
	}
	return out, nil
}

func (w localWriter) Close() error { return nil }
