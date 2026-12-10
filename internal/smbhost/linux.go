//go:build linux

package smbhost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// Probe reports Linux SMB host capabilities. The unprivileged daemon cannot
// auto-create Samba shares; admins use `sudo netdeployd smb create`.
func Probe(dataDir string) Capabilities {
	return Capabilities{
		CanAutoCreate:    false,
		AutoCreateReason: "Automatic SMB share creation is only available on Windows hosts. On Linux, run 'sudo netdeployd smb create' to configure Samba.",
		DefaultSharePath: "/srv/netdeploy-share",
		HostAddresses:    enumerateIPv4Addresses(),
	}
}

// AutoCreate is only supported on Windows hosts.
func AutoCreate(ctx context.Context, req CreateRequest) (CreateResult, error) {
	return CreateResult{}, ErrUnsupportedHost
}

// CreateLinuxSamba configures a local Samba share and systemd drop-in. It must
// be run as root (via `sudo netdeployd smb create`).
func CreateLinuxSamba(ctx context.Context, req LinuxCreateRequest) (CreateResult, error) {
	if os.Geteuid() != 0 {
		return CreateResult{}, errors.New("smbhost: must be run as root (try: sudo netdeployd smb create ...)")
	}
	if _, err := exec.LookPath("smbd"); err != nil {
		return CreateResult{}, errors.New("smbhost: smbd not found; install Samba first (e.g. sudo apt install samba)")
	}
	if _, err := exec.LookPath("smbpasswd"); err != nil {
		return CreateResult{}, errors.New("smbhost: smbpasswd not found; install Samba first (e.g. sudo apt install samba)")
	}
	return createLinuxSambaWithRunner(ctx, req, execCommandRunner, defaultLinuxPaths)
}

// PreserveDataDirOwnership restores the data directory's uid:gid on files
// touched by a root offline CLI command (such as netdeploy.db and secrets.key)
// so the unprivileged netdeploy service can still access them.
func PreserveDataDirOwnership(dataDir string) error {
	fi, err := os.Stat(dataDir)
	if err != nil {
		return fmt.Errorf("smbhost: stat data dir: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	uid, gid := int(st.Uid), int(st.Gid)
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return fmt.Errorf("smbhost: read data dir: %w", err)
	}
	for _, entry := range entries {
		p := filepath.Join(dataDir, entry.Name())
		if err := os.Lchown(p, uid, gid); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("smbhost: chown %s: %w", p, err)
		}
	}
	return nil
}
