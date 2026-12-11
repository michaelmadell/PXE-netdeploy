// Package smbhost probes host capabilities and creates OS-managed SMB shares
// on Windows (via PowerShell/icacls) and Linux (via Samba + systemd drop-in).
// netdeployd itself never runs an embedded SMB server (ADR 0007).
package smbhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// ErrUnsupportedHost is returned when host share auto-creation is not
// supported on the current operating system.
var ErrUnsupportedHost = errors.New("smbhost: host share auto-creation is not supported on this operating system")

// HostAddress describes a non-loopback IPv4 address on the host.
type HostAddress struct {
	Address         string
	InterfaceName   string
	NetworkCategory string // "domain", "private", "public", or ""
}

// Capabilities reports whether this host can auto-create an SMB share from the
// running server process and lists candidate host IPv4 addresses.
type Capabilities struct {
	CanAutoCreate    bool
	AutoCreateReason string
	DefaultSharePath string
	HostAddresses    []HostAddress
}

// CreateRequest is the input for Windows host SMB share auto-creation.
type CreateRequest struct {
	DataDir             string
	ShareName           string
	LocalPath           string
	HostAddress         string
	Username            string
	Password            string
	SetInterfacePrivate bool
}

// LinuxCreateRequest is the input for the offline root CLI helper
// `sudo netdeployd smb create`.
type LinuxCreateRequest struct {
	DataDir     string
	ShareName   string
	LocalPath   string
	HostAddress string
	Username    string
	Password    string
	ServiceUser string
}

// CreateResult is returned when a host SMB share is created or configured.
type CreateResult struct {
	UNCPath   string
	LocalPath string
	Warnings  []string
}

var (
	safeNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	hostAddrRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]{0,252}$`)
)

const minPasswordLen = 8

type cmdRequest struct {
	Name  string
	Args  []string
	Stdin string
	Env   []string
}

type cmdRunner func(ctx context.Context, req cmdRequest) (stdout, stderr string, err error)

func execCommandRunner(ctx context.Context, req cmdRequest) (string, string, error) {
	cmd := exec.CommandContext(ctx, req.Name, req.Args...)
	if req.Stdin != "" {
		cmd.Stdin = strings.NewReader(req.Stdin)
	}
	if len(req.Env) > 0 {
		cmd.Env = append(os.Environ(), req.Env...)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func redactString(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" && strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}

func redactError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	redacted := redactString(msg, secrets...)
	if redacted == msg {
		return err
	}
	return errors.New(redacted)
}

func formatCmdError(step, stderr string, err error, secrets ...string) error {
	detail := strings.TrimSpace(stderr)
	if detail != "" {
		return redactError(fmt.Errorf("smbhost: %s: %w: %s", step, err, detail), secrets...)
	}
	return redactError(fmt.Errorf("smbhost: %s: %w", step, err), secrets...)
}

func isSameOrInside(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	absParent, err := filepath.Abs(parent)
	if err != nil {
		absParent = filepath.Clean(parent)
	}
	absChild, err := filepath.Abs(child)
	if err != nil {
		absChild = filepath.Clean(child)
	}
	if runtime.GOOS == "windows" {
		absParent = strings.ToLower(absParent)
		absChild = strings.ToLower(absChild)
	}
	rel, err := filepath.Rel(absParent, absChild)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// ValidateLocalPath validates a share's local folder path: it must be non-empty,
// contain no CR/LF characters, be absolute, and must not be equal to, inside, or
// a parent of any of forbiddenDirs (such as netdeploy's data or content directory).
func ValidateLocalPath(localPath string, forbiddenDirs ...string) error {
	if strings.TrimSpace(localPath) == "" {
		return errors.New("smbhost: localPath is required")
	}
	if strings.ContainsAny(localPath, "\r\n") {
		return errors.New("smbhost: localPath must not contain CR or LF characters")
	}
	cleaned := filepath.Clean(localPath)
	if !filepath.IsAbs(cleaned) {
		return errors.New("smbhost: localPath must be an absolute path")
	}
	for _, dir := range forbiddenDirs {
		if dir == "" {
			continue
		}
		if isSameOrInside(dir, cleaned) || isSameOrInside(cleaned, dir) {
			return errors.New("smbhost: share path must not be equal to, inside, or a parent of the netdeploy data or content directory")
		}
	}
	return nil
}

func validateCommon(dataDir, shareName, localPath, hostAddress, username, password string) error {
	if !safeNameRE.MatchString(shareName) {
		return errors.New("smbhost: shareName must be 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if !safeNameRE.MatchString(username) {
		return errors.New("smbhost: username must be 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if len([]rune(password)) < minPasswordLen {
		return fmt.Errorf("smbhost: password must be at least %d characters", minPasswordLen)
	}
	if strings.ContainsAny(password, "\r\n") {
		return errors.New("smbhost: password must not contain CR or LF characters")
	}
	if err := ValidateLocalPath(localPath, dataDir); err != nil {
		return err
	}
	if !hostAddrRE.MatchString(hostAddress) {
		return errors.New("smbhost: hostAddress must be a valid IP address or hostname")
	}
	return nil
}

func validateCreateRequest(req CreateRequest) error {
	return validateCommon(req.DataDir, req.ShareName, req.LocalPath, req.HostAddress, req.Username, req.Password)
}

func validateLinuxCreateRequest(req LinuxCreateRequest) error {
	if err := validateCommon(req.DataDir, req.ShareName, req.LocalPath, req.HostAddress, req.Username, req.Password); err != nil {
		return err
	}
	if req.ServiceUser != "" && !safeNameRE.MatchString(req.ServiceUser) {
		return errors.New("smbhost: serviceUser must be 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	return nil
}

// RenderSambaShareConfig renders the Samba share definition written to
// /etc/samba/netdeploy.conf.
func RenderSambaShareConfig(shareName, localPath, username string) string {
	return fmt.Sprintf(`# Managed by netdeployd smb create
[%s]
   path = %s
   read only = yes
   guest ok = no
   browseable = yes
   valid users = %s
   force user = %s
`, shareName, localPath, username, username)
}

// RenderSystemdDropIn renders the systemd drop-in granting netdeployd write
// access to localPath while keeping ProtectSystem=strict (ADR 0030).
func RenderSystemdDropIn(localPath string) string {
	return fmt.Sprintf(`# Managed by netdeployd smb create
[Service]
ReadWritePaths=%s
`, localPath)
}

// enumerateIPv4Addresses returns non-loopback IPv4 addresses on active
// interfaces.
func enumerateIPv4Addresses() []HostAddress {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []HostAddress
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			v4 := ip.To4()
			if v4 == nil {
				continue
			}
			out = append(out, HostAddress{
				Address:       v4.String(),
				InterfaceName: iface.Name,
			})
		}
	}
	return out
}

func psSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func autoCreateWithRunner(ctx context.Context, req CreateRequest, run cmdRunner, hostAddrs []HostAddress) (CreateResult, error) {
	if err := validateCreateRequest(req); err != nil {
		return CreateResult{}, redactError(err, req.Password)
	}
	req.LocalPath = filepath.Clean(req.LocalPath)

	if err := os.MkdirAll(req.LocalPath, 0o755); err != nil {
		return CreateResult{}, redactError(fmt.Errorf("smbhost: create share directory: %w", err), req.Password)
	}

	// 1. Create or update the dedicated local Windows user. Password is passed
	// via stdin (never command-line arguments).
	userScript := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$raw = [Console]::In.ReadLine()
$pw = ConvertTo-SecureString -String $raw -AsPlainText -Force
$name = %s
$existing = Get-LocalUser -Name $name -ErrorAction SilentlyContinue
if ($null -ne $existing) {
    Set-LocalUser -Name $name -Password $pw -PasswordNeverExpires $true -UserMayNotChangePassword $true
} else {
    New-LocalUser -Name $name -Password $pw -PasswordNeverExpires -UserMayNotChangePassword -Description 'netdeploy SMB read-only share account' | Out-Null
}
`, psSingleQuote(req.Username))
	if _, stderr, err := run(ctx, cmdRequest{
		Name:  "powershell.exe",
		Args:  []string{"-NoProfile", "-NonInteractive", "-Command", userScript},
		Stdin: req.Password + "\n",
	}); err != nil {
		return CreateResult{}, formatCmdError("configure local user", stderr, err, req.Password)
	}

	// 2. Configure NTFS ACLs: SYSTEM + Administrators = FullControl; user = ReadAndExecute.
	if _, stderr, err := run(ctx, cmdRequest{
		Name: "icacls",
		Args: []string{
			req.LocalPath,
			"/inheritance:r",
			"/grant:r",
			"*S-1-5-18:(OI)(CI)F",
			"*S-1-5-32-544:(OI)(CI)F",
			req.Username + ":(OI)(CI)RX",
		},
	}); err != nil {
		return CreateResult{}, formatCmdError("set share directory ACLs", stderr, err, req.Password)
	}

	// 3. Create or verify the SMB share with read-only access for req.Username.
	shareScript := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$shareName = %s
$sharePath = %s
$user = %s
$existing = Get-SmbShare -Name $shareName -ErrorAction SilentlyContinue
if ($null -ne $existing) {
    if ($existing.Path -ne $sharePath) {
        throw "SMB share '$shareName' already exists with a different path ($($existing.Path))"
    }
    Grant-SmbShareAccess -Name $shareName -AccountName $user -AccessRight Read -Force | Out-Null
    Revoke-SmbShareAccess -Name $shareName -AccountName 'Everyone' -Force -ErrorAction SilentlyContinue | Out-Null
} else {
    New-SmbShare -Name $shareName -Path $sharePath -ReadAccess $user -FullAccess 'BUILTIN\Administrators','NT AUTHORITY\SYSTEM' | Out-Null
}
`, psSingleQuote(req.ShareName), psSingleQuote(req.LocalPath), psSingleQuote(req.Username))
	if _, stderr, err := run(ctx, cmdRequest{
		Name: "powershell.exe",
		Args: []string{"-NoProfile", "-NonInteractive", "-Command", shareScript},
	}); err != nil {
		return CreateResult{}, formatCmdError("create SMB share", stderr, err, req.Password)
	}

	// 4. Enable Windows Firewall SMB-In rule on Domain and Private profiles only.
	fwScript := `$ErrorActionPreference = 'Stop'
Get-NetFirewallRule -DisplayName 'File and Printer Sharing (SMB-In)' |
    Where-Object { $_.Profile.ToString() -match '^(Domain|Private)(,\s*(Domain|Private))*$' } |
    Enable-NetFirewallRule
`
	if _, stderr, err := run(ctx, cmdRequest{
		Name: "powershell.exe",
		Args: []string{"-NoProfile", "-NonInteractive", "-Command", fwScript},
	}); err != nil {
		return CreateResult{}, formatCmdError("enable SMB firewall rule", stderr, err, req.Password)
	}

	// 5. Handle Public network profile on the selected host interface.
	var warnings []string
	for _, ha := range hostAddrs {
		if ha.Address == req.HostAddress && ha.NetworkCategory == "public" && ha.InterfaceName != "" {
			if req.SetInterfacePrivate {
				netScript := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
Set-NetConnectionProfile -InterfaceAlias %s -NetworkCategory Private
`, psSingleQuote(ha.InterfaceName))
				if _, stderr, err := run(ctx, cmdRequest{
					Name: "powershell.exe",
					Args: []string{"-NoProfile", "-NonInteractive", "-Command", netScript},
				}); err != nil {
					return CreateResult{}, formatCmdError("set interface network category to Private", stderr, err, req.Password)
				}
			} else {
				warnings = append(warnings, fmt.Sprintf("Network interface %q (%s) is currently set to Public; Windows Firewall blocks SMB on Public networks. Switch it to Private to allow WinPE clients to connect.", ha.InterfaceName, ha.Address))
			}
			break
		}
	}

	return CreateResult{
		UNCPath:   fmt.Sprintf(`\\%s\%s`, req.HostAddress, req.ShareName),
		LocalPath: req.LocalPath,
		Warnings:  warnings,
	}, nil
}

type linuxPaths struct {
	sambaIncludePath string
	sambaMainPath    string
	systemdDropIn    string
}

var defaultLinuxPaths = linuxPaths{
	sambaIncludePath: "/etc/samba/netdeploy.conf",
	sambaMainPath:    "/etc/samba/smb.conf",
	systemdDropIn:    "/etc/systemd/system/netdeploy.service.d/smb-share.conf",
}

func createLinuxSambaWithRunner(ctx context.Context, req LinuxCreateRequest, run cmdRunner, paths linuxPaths) (CreateResult, error) {
	if req.ServiceUser == "" {
		req.ServiceUser = "netdeploy"
	}
	if err := validateLinuxCreateRequest(req); err != nil {
		return CreateResult{}, redactError(err, req.Password)
	}
	req.LocalPath = filepath.Clean(req.LocalPath)

	// 1. Ensure the dedicated nologin local user exists.
	if _, _, err := run(ctx, cmdRequest{Name: "id", Args: []string{"-u", req.Username}}); err != nil {
		if _, stderr, err := run(ctx, cmdRequest{
			Name: "useradd",
			Args: []string{"--system", "--no-create-home", "--shell", "/usr/sbin/nologin", req.Username},
		}); err != nil {
			return CreateResult{}, formatCmdError("create local SMB user", stderr, err, req.Password)
		}
	}

	// 2. Create share directory owned by <serviceUser>:<username> with mode 2750.
	if err := os.MkdirAll(req.LocalPath, 0o750); err != nil {
		return CreateResult{}, redactError(fmt.Errorf("smbhost: create share directory: %w", err), req.Password)
	}
	if _, stderr, err := run(ctx, cmdRequest{
		Name: "chown",
		Args: []string{req.ServiceUser + ":" + req.Username, req.LocalPath},
	}); err != nil {
		return CreateResult{}, formatCmdError("chown share directory", stderr, err, req.Password)
	}
	if _, stderr, err := run(ctx, cmdRequest{
		Name: "chmod",
		Args: []string{"2750", req.LocalPath},
	}); err != nil {
		return CreateResult{}, formatCmdError("chmod share directory", stderr, err, req.Password)
	}

	// 3. Configure Samba user password via stdin (never CLI arguments).
	if _, stderr, err := run(ctx, cmdRequest{
		Name:  "smbpasswd",
		Args:  []string{"-a", "-s", req.Username},
		Stdin: req.Password + "\n" + req.Password + "\n",
	}); err != nil {
		return CreateResult{}, formatCmdError("set Samba password", stderr, err, req.Password)
	}
	if _, stderr, err := run(ctx, cmdRequest{
		Name: "smbpasswd",
		Args: []string{"-e", req.Username},
	}); err != nil {
		return CreateResult{}, formatCmdError("enable Samba user", stderr, err, req.Password)
	}

	// 4. Write Samba share include file and ensure smb.conf includes it.
	if err := os.MkdirAll(filepath.Dir(paths.sambaIncludePath), 0o755); err != nil {
		return CreateResult{}, redactError(fmt.Errorf("smbhost: create samba config directory: %w", err), req.Password)
	}
	shareCfg := RenderSambaShareConfig(req.ShareName, req.LocalPath, req.Username)
	if err := os.WriteFile(paths.sambaIncludePath, []byte(shareCfg), 0o644); err != nil {
		return CreateResult{}, redactError(fmt.Errorf("smbhost: write %s: %w", paths.sambaIncludePath, err), req.Password)
	}

	includeLine := "include = " + paths.sambaIncludePath
	mainData, err := os.ReadFile(paths.sambaMainPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return CreateResult{}, redactError(fmt.Errorf("smbhost: read %s: %w", paths.sambaMainPath, err), req.Password)
	}
	if !strings.Contains(string(mainData), includeLine) {
		var buf bytes.Buffer
		buf.Write(mainData)
		if len(mainData) > 0 && mainData[len(mainData)-1] != '\n' {
			buf.WriteByte('\n')
		}
		buf.WriteString("\n# Included by netdeployd smb create\n")
		buf.WriteString(includeLine + "\n")
		if err := os.WriteFile(paths.sambaMainPath, buf.Bytes(), 0o644); err != nil {
			return CreateResult{}, redactError(fmt.Errorf("smbhost: update %s: %w", paths.sambaMainPath, err), req.Password)
		}
	}

	// 5. Reload smbd.
	var warnings []string
	if _, stderr, err := run(ctx, cmdRequest{Name: "systemctl", Args: []string{"reload", "smbd"}}); err != nil {
		if _, stderr2, err2 := run(ctx, cmdRequest{Name: "smbcontrol", Args: []string{"smbd", "reload-config"}}); err2 != nil {
			warnings = append(warnings, fmt.Sprintf("Could not reload smbd automatically (%v; %s). Reload or restart smbd manually.", err, strings.TrimSpace(stderr+" "+stderr2)))
		}
	}

	// 6. Write systemd drop-in and reload systemd daemon.
	if err := os.MkdirAll(filepath.Dir(paths.systemdDropIn), 0o755); err != nil {
		return CreateResult{}, redactError(fmt.Errorf("smbhost: create systemd drop-in directory: %w", err), req.Password)
	}
	dropIn := RenderSystemdDropIn(req.LocalPath)
	if err := os.WriteFile(paths.systemdDropIn, []byte(dropIn), 0o644); err != nil {
		return CreateResult{}, redactError(fmt.Errorf("smbhost: write %s: %w", paths.systemdDropIn, err), req.Password)
	}
	if _, stderr, err := run(ctx, cmdRequest{Name: "systemctl", Args: []string{"daemon-reload"}}); err != nil {
		warnings = append(warnings, fmt.Sprintf("Could not run systemctl daemon-reload (%v: %s). Run 'sudo systemctl daemon-reload' manually.", err, strings.TrimSpace(stderr)))
	}

	return CreateResult{
		UNCPath:   fmt.Sprintf(`\\%s\%s`, req.HostAddress, req.ShareName),
		LocalPath: req.LocalPath,
		Warnings:  warnings,
	}, nil
}
