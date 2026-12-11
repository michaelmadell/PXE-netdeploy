// Package smbclient provides shared UNC path parsing and SMB2/3 client access
// backed by go-smb2 (used by backups and SMB deployment targets).
package smbclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"path"
	"strings"
	"time"

	"github.com/cloudsoda/go-smb2"
)

// Credential logs on to an SMB share. Username may be `user`, `DOMAIN\user`,
// or `user@domain`. Plaintext passwords are never logged or included in errors.
type Credential struct {
	Username string
	Password string
}

// Entry is a directory entry on an SMB share.
type Entry struct {
	Name string
	Dir  bool
	Size int64
}

// ParseUNC parses \\server\share[\dir...] or //server/share[/dir...] into
// host, share, and '/'-separated subdirectory (empty if none).
func ParseUNC(unc string) (host, share, sub string, err error) {
	s := strings.ReplaceAll(unc, `\`, "/")
	if !strings.HasPrefix(s, "//") {
		return "", "", "", fmt.Errorf(`%q is not a UNC path (\\server\share\folder)`, unc)
	}
	parts := strings.Split(strings.Trim(s[2:], "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", fmt.Errorf(`%q needs a server and a share (\\server\share\folder)`, unc)
	}
	for _, x := range parts {
		if x == "" || x == "." || x == ".." {
			return "", "", "", fmt.Errorf("%q has an empty or relative component", unc)
		}
	}
	return parts[0], parts[1], strings.Join(parts[2:], "/"), nil
}

// FormatUNC formats host, share, and optional '/'-separated sub into a
// Windows-style UNC path.
func FormatUNC(host, share, sub string) string {
	s := `\\` + host + `\` + share
	if sub != "" {
		s += `\` + strings.ReplaceAll(sub, "/", `\`)
	}
	return s
}

// Share is a mounted SMB2/3 share scoped to an optional subdirectory.
// Paths passed to its methods are '/'-separated and relative to that base.
type Share struct {
	host      string
	shareName string
	sub       string
	session   *smb2.Session
	share     *smb2.Share
}

// Dial connects to the SMB share named by unc using cred. A nil cred connects
// anonymously / as guest.
func Dial(ctx context.Context, unc string, cred *Credential) (*Share, error) {
	host, shareName, sub, err := ParseUNC(unc)
	if err != nil {
		return nil, err
	}
	ini := &smb2.NTLMInitiator{}
	userLabel := "anonymous"
	if cred != nil {
		ini.User = cred.Username
		ini.Password = cred.Password
		if dom, user, ok := strings.Cut(cred.Username, `\`); ok {
			ini.Domain, ini.User = dom, user
		}
		if cred.Username != "" {
			userLabel = cred.Username
		}
	}
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	addr := host
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, "445")
	}
	sess, err := (&smb2.Dialer{Initiator: ini}).Dial(dctx, addr)
	if err != nil {
		return nil, fmt.Errorf("smbclient: connect to %s as %s: %w", host, userLabel, err)
	}
	sh, err := sess.Mount(shareName)
	if err != nil {
		_ = sess.Logoff()
		return nil, fmt.Errorf("smbclient: open share %s: %w", FormatUNC(host, shareName, sub), err)
	}
	return &Share{
		host:      host,
		shareName: shareName,
		sub:       sub,
		session:   sess,
		share:     sh,
	}, nil
}

// String returns the formatted UNC path for this share.
func (s *Share) String() string { return FormatUNC(s.host, s.shareName, s.sub) }

// Sub returns the '/'-separated base subdirectory within the share, if any.
func (s *Share) Sub() string { return s.sub }

func (s *Share) abs(p string) string {
	return strings.Trim(path.Join(s.sub, p), "/")
}

// MkdirAll creates p and any missing parent directories.
func (s *Share) MkdirAll(p string) error {
	return s.share.MkdirAll(s.abs(p), 0o755)
}

// ReadDir lists directory entries at p.
func (s *Share) ReadDir(p string) ([]Entry, error) {
	fis, err := s.share.ReadDir(s.abs(p))
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(fis))
	for _, fi := range fis {
		out = append(out, Entry{Name: fi.Name(), Dir: fi.IsDir(), Size: fi.Size()})
	}
	return out, nil
}

// Create creates or truncates the file at p.
func (s *Share) Create(p string) (io.WriteCloser, error) {
	return s.share.Create(s.abs(p))
}

// Open opens the file at p for reading.
func (s *Share) Open(p string) (io.ReadCloser, error) {
	return s.share.Open(s.abs(p))
}

// Rename renames from to to, replacing an existing file.
func (s *Share) Rename(from, to string) error {
	return s.share.Rename(s.abs(from), s.abs(to))
}

// Remove deletes the file or empty directory at p.
func (s *Share) Remove(p string) error {
	return s.share.Remove(s.abs(p))
}

// RemoveAll deletes p and any children. Missing paths return nil.
func (s *Share) RemoveAll(p string) error {
	err := s.share.RemoveAll(s.abs(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Close unmounts the share and logs off the SMB session.
func (s *Share) Close() error {
	_ = s.share.Umount()
	return s.session.Logoff()
}
