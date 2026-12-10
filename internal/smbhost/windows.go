//go:build windows

package smbhost

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/michaelmadell/pxe-netdeploy/internal/hostcheck"
)

func defaultWindowsSharePath(dataDir string) string {
	if dataDir == "" {
		return `C:\ProgramData\netdeploy-share`
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		abs = filepath.Clean(dataDir)
	}
	return filepath.Join(filepath.Dir(abs), "netdeploy-share")
}

// Probe inspects Windows elevation status, default share path, and host IPv4
// addresses with their Windows Firewall network category.
func Probe(dataDir string) Capabilities {
	privs := hostcheck.Probe()
	caps := Capabilities{
		CanAutoCreate:    privs.Elevated,
		DefaultSharePath: defaultWindowsSharePath(dataDir),
		HostAddresses:    probeWindowsHostAddresses(context.Background()),
	}
	if !privs.Elevated {
		caps.AutoCreateReason = "netdeployd must run with administrator privileges (or as a Windows service) to auto-create an SMB share."
	}
	return caps
}

// AutoCreate creates a local read-only account, share directory with restricted
// NTFS ACLs, Windows SMB share, and Domain/Private firewall rule.
func AutoCreate(ctx context.Context, req CreateRequest) (CreateResult, error) {
	if !hostcheck.Probe().Elevated {
		return CreateResult{}, errors.New("smbhost: administrator privileges are required to auto-create an SMB share")
	}
	if req.LocalPath == "" {
		req.LocalPath = defaultWindowsSharePath(req.DataDir)
	}
	addrs := probeWindowsHostAddresses(ctx)
	if req.HostAddress == "" && len(addrs) > 0 {
		req.HostAddress = addrs[0].Address
	}
	return autoCreateWithRunner(ctx, req, execCommandRunner, addrs)
}

// CreateLinuxSamba is only supported on Linux hosts.
func CreateLinuxSamba(ctx context.Context, req LinuxCreateRequest) (CreateResult, error) {
	return CreateResult{}, ErrUnsupportedHost
}

// PreserveDataDirOwnership is a no-op on Windows.
func PreserveDataDirOwnership(dataDir string) error {
	return nil
}

type netConnectionProfile struct {
	InterfaceAlias  string `json:"InterfaceAlias"`
	NetworkCategory string `json:"NetworkCategory"`
}

func probeWindowsHostAddresses(parent context.Context) []HostAddress {
	addrs := enumerateIPv4Addresses()
	if len(addrs) == 0 {
		return addrs
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	const script = `Get-NetConnectionProfile -ErrorAction SilentlyContinue | ForEach-Object { [PSCustomObject]@{ InterfaceAlias = $_.InterfaceAlias; NetworkCategory = $_.NetworkCategory.ToString() } } | ConvertTo-Json -Compress`
	stdout, _, err := execCommandRunner(ctx, cmdRequest{
		Name: "powershell.exe",
		Args: []string{"-NoProfile", "-NonInteractive", "-Command", script},
	})
	if err != nil {
		return addrs
	}
	cats := parseNetConnectionProfiles(stdout)
	for i := range addrs {
		if cat, ok := cats[strings.ToLower(addrs[i].InterfaceName)]; ok {
			addrs[i].NetworkCategory = cat
		}
	}
	return addrs
}

func parseNetConnectionProfiles(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var list []netConnectionProfile
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			return nil
		}
	} else {
		var single netConnectionProfile
		if err := json.Unmarshal([]byte(raw), &single); err != nil {
			return nil
		}
		list = []netConnectionProfile{single}
	}
	out := make(map[string]string, len(list))
	for _, p := range list {
		if p.InterfaceAlias == "" {
			continue
		}
		out[strings.ToLower(p.InterfaceAlias)] = normalizeNetworkCategory(p.NetworkCategory)
	}
	return out
}

func normalizeNetworkCategory(cat string) string {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "domainauthenticated", "domain":
		return "domain"
	case "private":
		return "private"
	case "public":
		return "public"
	default:
		return ""
	}
}
