package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/michaelmadell/pxe-netdeploy/internal/smbclient"
)

// Destination types.
const (
	TypeLocal = "local"
	TypeSMB   = "smb"
)

// Entry is a directory entry at a destination.
type Entry struct {
	Name string
	Dir  bool
	Size int64
}

// Dest is where backups are written: a folder, local or on a share. Paths
// are '/'-separated and relative to the destination's base. Missing paths
// give errors matching fs.ErrNotExist.
type Dest interface {
	String() string
	MkdirAll(p string) error
	ReadDir(p string) ([]Entry, error)
	Create(p string) (io.WriteCloser, error) // truncates
	Open(p string) (io.ReadCloser, error)
	Rename(from, to string) error // replaces an existing file
	Remove(p string) error
	RemoveAll(p string) error
	Close() error
}

// Credential logs on to a share. Username is `user`, `DOMAIN\user` or
// `user@domain`.
type Credential struct{ Username, Password string }

// OpenDest opens a destination. path is absolute for local, UNC for smb.
func OpenDest(ctx context.Context, typ, p string, cred *Credential) (Dest, error) {
	switch typ {
	case TypeLocal:
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("backup: %q is not an absolute path", p)
		}
		if err := os.MkdirAll(p, 0o700); err != nil {
			return nil, fmt.Errorf("backup: destination %s: %w", p, err)
		}
		return localDest(p), nil
	case TypeSMB:
		if cred == nil {
			return nil, errors.New("backup: an SMB destination needs a credential")
		}
		return openSMB(ctx, p, *cred)
	}
	return nil, fmt.Errorf("backup: unknown destination type %q", typ)
}

// ---------------------------------------------------------------- local

type localDest string

func (d localDest) String() string           { return string(d) }
func (d localDest) abs(p string) string      { return filepath.Join(string(d), filepath.FromSlash(p)) }
func (d localDest) MkdirAll(p string) error  { return os.MkdirAll(d.abs(p), 0o700) }
func (d localDest) Remove(p string) error    { return os.Remove(d.abs(p)) }
func (d localDest) RemoveAll(p string) error { return os.RemoveAll(d.abs(p)) }
func (d localDest) Close() error             { return nil }
func (d localDest) Rename(from, to string) error {
	return os.Rename(d.abs(from), d.abs(to))
}
func (d localDest) Create(p string) (io.WriteCloser, error) {
	return os.OpenFile(d.abs(p), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
}
func (d localDest) Open(p string) (io.ReadCloser, error) { return os.Open(d.abs(p)) }
func (d localDest) ReadDir(p string) ([]Entry, error) {
	es, err := os.ReadDir(d.abs(p))
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(es))
	for _, e := range es {
		var size int64
		if !e.IsDir() {
			if fi, err := e.Info(); err == nil {
				size = fi.Size()
			}
		}
		out = append(out, Entry{Name: e.Name(), Dir: e.IsDir(), Size: size})
	}
	return out, nil
}

// ---------------------------------------------------------------- SMB

// UNC is a parsed \\server\share\dir path.
type UNC struct{ Server, Share, Dir string }

// ParseUNC accepts \\server\share[\dir...] or //server/share[/dir...].
func ParseUNC(p string) (UNC, error) {
	host, share, sub, err := smbclient.ParseUNC(p)
	if err != nil {
		return UNC{}, err
	}
	return UNC{Server: host, Share: share, Dir: sub}, nil
}

func (u UNC) String() string {
	return smbclient.FormatUNC(u.Server, u.Share, u.Dir)
}

type smbDest struct {
	share *smbclient.Share
}

func openSMB(ctx context.Context, p string, cred Credential) (Dest, error) {
	sh, err := smbclient.Dial(ctx, p, &smbclient.Credential{Username: cred.Username, Password: cred.Password})
	if err != nil {
		return nil, fmt.Errorf("backup: %w", err)
	}
	if sh.Sub() != "" {
		if err := sh.MkdirAll(""); err != nil {
			_ = sh.Close()
			return nil, fmt.Errorf("backup: create %s: %w", sh, err)
		}
	}
	return &smbDest{share: sh}, nil
}

func (d *smbDest) String() string                      { return d.share.String() }
func (d *smbDest) MkdirAll(p string) error             { return d.share.MkdirAll(p) }
func (d *smbDest) Remove(p string) error               { return d.share.Remove(p) }
func (d *smbDest) RemoveAll(p string) error            { return d.share.RemoveAll(p) }
func (d *smbDest) Rename(from, to string) error        { return d.share.Rename(from, to) }
func (d *smbDest) Create(p string) (io.WriteCloser, error) { return d.share.Create(p) }
func (d *smbDest) Open(p string) (io.ReadCloser, error)    { return d.share.Open(p) }
func (d *smbDest) ReadDir(p string) ([]Entry, error) {
	es, err := d.share.ReadDir(p)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(es))
	for _, e := range es {
		out = append(out, Entry{Name: e.Name, Dir: e.Dir, Size: e.Size})
	}
	return out, nil
}
func (d *smbDest) Close() error { return d.share.Close() }
