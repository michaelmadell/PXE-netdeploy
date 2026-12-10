package deploy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/michaelmadell/pxe-netdeploy/internal/agent/client"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/disk"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/firmware"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/wire"
)

type smbFakeRunner struct {
	cmds    []string
	handler func(ctx context.Context, name string, args ...string) (string, error)
}

func (r *smbFakeRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	r.cmds = append(r.cmds, filepath.Base(name)+" "+strings.Join(args, " "))
	if r.handler != nil {
		return r.handler(ctx, name, args...)
	}
	return "ok", nil
}

type fakeFirmwareVars map[string][]byte

func (f fakeFirmwareVars) Get(name string) ([]byte, error) {
	if b, ok := f[name]; ok {
		return b, nil
	}
	return nil, firmware.ErrNotFound
}

func (f fakeFirmwareVars) Set(name string, b []byte) error {
	if len(b) == 0 {
		delete(f, name)
		return nil
	}
	f[name] = append([]byte(nil), b...)
	return nil
}

func makeNetLoadOption(desc string) []byte {
	mac := []byte{3, 11, 37, 0}
	mac = append(mac, make([]byte, 33)...)
	path := append(mac, 0x7F, 0xFF, 4, 0)
	b := make([]byte, 6)
	b[0] = 1
	binary.LittleEndian.PutUint16(b[4:], uint16(len(path)))
	for _, c := range utf16.Encode([]rune(desc)) {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	b = append(b, 0, 0)
	return append(b, path...)
}

func encodeBootOrder(nums ...uint16) []byte {
	b := make([]byte, len(nums)*2)
	for i, n := range nums {
		binary.LittleEndian.PutUint16(b[i*2:], n)
	}
	return b
}

func decodeBootOrder(b []byte) []uint16 {
	out := make([]uint16, len(b)/2)
	for i := range out {
		out[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return out
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

func TestInstallSMBHappyPathWithDriversAnd2023CA(t *testing.T) {
	const secretPass = "SuperSecretSMBPass!42"

	files := map[string]string{}
	add := func(data string) wire.File {
		sha, f := file(t, data)
		files[sha] = data
		f.ContentURL = "/api/v1/agent/files/" + sha
		return f
	}
	inf := add("[Version]")
	inf.Path = "1/e1r.inf"

	var gotUnattendQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/unattend" {
			gotUnattendQuery = r.URL.RawQuery
			w.Write([]byte("<unattend/>"))
			return
		}
		w.Write([]byte(files[filepath.Base(r.URL.Path)]))
	}))
	defer srv.Close()

	c, err := client.New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	drive := func(l string) string { return filepath.Join(root, l) }
	work := t.TempDir()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var stages []string
	runner := &smbFakeRunner{}
	runner.handler = func(ctx context.Context, name string, args ...string) (string, error) {
		base := strings.ToLower(filepath.Base(name))
		joined := strings.Join(args, " ")
		switch {
		case base == "net.exe" && strings.HasPrefix(joined, "use * "):
			return "Drive Z: is now connected to \\\\10.77.0.1\\netdeploy-images.\n\nThe command completed successfully.", nil
		case strings.EqualFold(filepath.Base(name), "setup.exe"):
			// Simulate setup.exe installing Windows onto C:.
			sys32 := filepath.Join(drive("C"), "Windows", "System32")
			if err := os.MkdirAll(sys32, 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(sys32, "ntoskrnl.exe"), []byte("MZ"), 0o644); err != nil {
				return "", err
			}
			return "", nil
		default:
			return "ok", nil
		}
	}

	agentLogPath := filepath.Join(work, "agent.log")
	if err := os.WriteFile(agentLogPath, []byte("agent log content\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	newESPGUID := firmware.GUID{1, 2, 3, 4}
	staleGUID := firmware.GUID{9, 9, 9, 9}
	newESPPart := firmware.Partition{Number: 1, StartLBA: 2048, SizeLBA: 532480, GUID: newESPGUID}
	fwVars := fakeFirmwareVars{
		"Boot0001":  makeNetLoadOption("EFI Network"),
		"Boot0002":  firmware.LoadOption("Windows Boot Manager", newESPPart, `\EFI\Microsoft\Boot\bootmgfw.efi`),
		"Boot0003":  firmware.LoadOption("Windows Boot Manager", firmware.Partition{Number: 1, StartLBA: 2048, SizeLBA: 532480, GUID: staleGUID}, `\EFI\Microsoft\Boot\bootmgfw.efi`),
		"BootOrder": encodeBootOrder(0x0001, 0x0003, 0x0002),
	}
	var gotVolPartLetter string

	plan := wire.Plan{
		DeploymentID:  "dep-smb-1",
		InstallMethod: "smb",
		UnattendURL:   strPtr("/agent/unattend"),
		OSDrivers:     []wire.File{inf},
		Cleanup: &struct {
			RemoveUnattend *bool `json:"removeUnattend,omitempty"`
		}{RemoveUnattend: boolPtr(true)},
		SMB: &struct {
			UNCPath   *string `json:"uncPath,omitempty"`
			Username  *string `json:"username"`
			Password  *string `json:"password"`
			SetupPath *string `json:"setupPath,omitempty"`
		}{
			UNCPath:   strPtr(`\\10.77.0.1\netdeploy-images`),
			Username:  strPtr("netdeploy-smb"),
			Password:  strPtr(secretPass),
			SetupPath: strPtr(`images\win11\setup.exe`),
		},
		BootOrderAfterDeploy: "disk-first",
		BootManager:          "windows-uefi-ca-2023",
	}

	env := Env{
		Client:   c,
		Run:      runner,
		Log:      logger,
		Work:     work,
		Drive:    drive,
		Wiped:    [][16]byte{staleGUID},
		AgentLog: agentLogPath,
		Firmware: func() (firmware.Vars, error) {
			return fwVars, nil
		},
		VolumePartition: func(letter string) (firmware.Partition, error) {
			gotVolPartLetter = letter
			return newESPPart, nil
		},
		PresentGUIDs: func() map[firmware.GUID]bool {
			return map[firmware.GUID]bool{newESPGUID: true}
		},
		Report: func(stage string, pct int, msg string) {
			if len(stages) == 0 || stages[len(stages)-1] != stage {
				stages = append(stages, stage)
			}
		},
	}

	if err := Install(context.Background(), env, plan, disk.Disk{Number: 1}); err != nil {
		t.Fatalf("Install failed: %v", err)
	}

	// Verify unattend fetched with ?disk=1.
	if gotUnattendQuery != "disk=1" {
		t.Errorf("unattend query = %q, want %q", gotUnattendQuery, "disk=1")
	}

	// Verify expected commands ran in order.
	cmds := strings.Join(runner.cmds, "\n")
	wantSubstrings := []string{
		`net.exe use * \\10.77.0.1\netdeploy-images`,
		`setup.exe /unattend:` + filepath.Join(work, "unattend.xml") + ` /noreboot`,
		`dism.exe /English /Image:` + drive("C") + ` /Add-Driver`,
		`bcdboot.exe ` + filepath.Join(drive("C"), "Windows") + ` /s S: /f UEFI /bootex`,
		`net.exe use Z: /delete /y`,
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(cmds, want) {
			t.Errorf("missing command %q in:\n%s", want, cmds)
		}
	}

	// Verify SetupComplete.cmd written on discovered Windows volume.
	if _, err := os.Stat(filepath.Join(drive("C"), "Windows", "Setup", "Scripts", "SetupComplete.cmd")); err != nil {
		t.Errorf("SetupComplete.cmd not written: %v", err)
	}

	// Verify VolumePartition read the temporary ESP letter.
	if gotVolPartLetter != "S" {
		t.Errorf("VolumePartition letter = %q, want %q", gotVolPartLetter, "S")
	}

	// Verify firmware BootOrder updated to disk-first and stale Boot0003 removed.
	order := decodeBootOrder(fwVars["BootOrder"])
	if len(order) != 2 || order[0] != 0x0002 || order[1] != 0x0001 {
		t.Errorf("BootOrder = %x, want [0002 0001]", order)
	}
	if _, exists := fwVars["Boot0003"]; exists {
		t.Errorf("stale Boot0003 was not removed")
	}

	// Verify agent.log was copied to the discovered Windows drive (C:), not W:.
	copiedLog, err := os.ReadFile(filepath.Join(drive("C"), "Windows", "Temp", "netdeploy-agent.log"))
	if err != nil {
		t.Fatalf("agent.log not copied to discovered Windows drive: %v", err)
	}
	if string(copiedLog) != "agent log content\n" {
		t.Errorf("copied agent.log = %q, want %q", string(copiedLog), "agent log content\n")
	}
	if _, err := os.Stat(filepath.Join(drive("W"), "Windows", "Temp", "netdeploy-agent.log")); err == nil {
		t.Errorf("agent.log should not be copied to hardcoded W: in SMB mode")
	}

	// Verify password never appears in logs.
	if strings.Contains(logBuf.String(), secretPass) {
		t.Errorf("SMB password leaked in logs:\n%s", logBuf.String())
	}
}

func TestInstallSMB2011CAMountsESPForBootOrderAndStaleCleanup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<unattend/>"))
	}))
	defer srv.Close()

	c, err := client.New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	drive := func(l string) string { return filepath.Join(root, l) }
	work := t.TempDir()

	agentLogPath := filepath.Join(work, "agent.log")
	if err := os.WriteFile(agentLogPath, []byte("2011-ca-agent-log\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	runner := &smbFakeRunner{}
	runner.handler = func(ctx context.Context, name string, args ...string) (string, error) {
		base := strings.ToLower(filepath.Base(name))
		joined := strings.Join(args, " ")
		switch {
		case base == "net.exe" && strings.HasPrefix(joined, "use * "):
			return "Drive Z: is now connected to \\\\10.77.0.1\\share.", nil
		case strings.EqualFold(filepath.Base(name), "setup.exe"):
			// Simulate setup.exe installing Windows onto D: (non-C:, non-W:).
			sys32 := filepath.Join(drive("D"), "Windows", "System32")
			if err := os.MkdirAll(sys32, 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(sys32, "ntoskrnl.exe"), []byte("MZ"), 0o644); err != nil {
				return "", err
			}
			return "", nil
		default:
			return "ok", nil
		}
	}

	newESPGUID := firmware.GUID{0xAA, 0xBB, 0xCC, 0xDD}
	staleGUID := firmware.GUID{0x11, 0x22, 0x33, 0x44}
	newESPPart := firmware.Partition{Number: 1, StartLBA: 2048, SizeLBA: 532480, GUID: newESPGUID}
	fwVars := fakeFirmwareVars{
		"Boot0001":  makeNetLoadOption("EFI Network"),
		"Boot0002":  firmware.LoadOption("Old Windows", firmware.Partition{Number: 1, StartLBA: 2048, SizeLBA: 532480, GUID: staleGUID}, `\EFI\Microsoft\Boot\bootmgfw.efi`),
		"BootOrder": encodeBootOrder(0x0001, 0x0002),
	}

	var gotVolPartLetter string
	plan := wire.Plan{
		DeploymentID:  "dep-smb-2011",
		InstallMethod: "smb",
		UnattendURL:   strPtr("/agent/unattend"),
		SMB: &struct {
			UNCPath   *string `json:"uncPath,omitempty"`
			Username  *string `json:"username"`
			Password  *string `json:"password"`
			SetupPath *string `json:"setupPath,omitempty"`
		}{
			UNCPath:   strPtr(`\\10.77.0.1\share`),
			SetupPath: strPtr(`setup.exe`),
		},
		BootOrderAfterDeploy: "disk-first",
		BootManager:          "windows-pca-2011",
	}

	env := Env{
		Client:   c,
		Run:      runner,
		Log:      slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		Work:     work,
		Drive:    drive,
		Wiped:    [][16]byte{staleGUID},
		AgentLog: agentLogPath,
		Firmware: func() (firmware.Vars, error) {
			return fwVars, nil
		},
		VolumePartition: func(letter string) (firmware.Partition, error) {
			gotVolPartLetter = letter
			return newESPPart, nil
		},
		PresentGUIDs: func() map[firmware.GUID]bool {
			return map[firmware.GUID]bool{newESPGUID: true}
		},
		Report: func(string, int, string) {},
	}

	if err := Install(context.Background(), env, plan, disk.Disk{Number: 0}); err != nil {
		t.Fatalf("Install failed: %v", err)
	}

	cmds := strings.Join(runner.cmds, "\n")
	if !strings.Contains(cmds, "diskpart.exe /s "+filepath.Join(work, "esp-assign.txt")) {
		t.Errorf("expected temporary ESP assign for windows-pca-2011 in:\n%s", cmds)
	}
	if !strings.Contains(cmds, "diskpart.exe /s "+filepath.Join(work, "esp-remove.txt")) {
		t.Errorf("expected temporary ESP remove for windows-pca-2011 in:\n%s", cmds)
	}
	if strings.Contains(cmds, "bcdboot.exe") {
		t.Errorf("did not expect bcdboot.exe for windows-pca-2011 in:\n%s", cmds)
	}
	if gotVolPartLetter != "S" {
		t.Errorf("VolumePartition letter = %q, want %q", gotVolPartLetter, "S")
	}

	// EnsureDiskEntry created a new entry for newESPPart and placed it first; stale Boot0002 removed.
	if _, exists := fwVars["Boot0002"]; exists {
		t.Errorf("stale Boot0002 was not removed")
	}
	order := decodeBootOrder(fwVars["BootOrder"])
	if len(order) != 2 || order[1] != 0x0001 {
		t.Fatalf("BootOrder = %x, want [<new-disk-entry> 0001]", order)
	}
	entries, err := firmware.Entries(fwVars)
	if err != nil {
		t.Fatalf("firmware.Entries: %v", err)
	}
	if len(entries) == 0 || entries[0].Partition.GUID != newESPGUID {
		t.Errorf("first boot entry GUID = %v, want %v", entries, newESPGUID)
	}

	// agent.log copied to D:\Windows\Temp\netdeploy-agent.log.
	copiedLog, err := os.ReadFile(filepath.Join(drive("D"), "Windows", "Temp", "netdeploy-agent.log"))
	if err != nil {
		t.Fatalf("agent.log not copied to discovered Windows drive D: %v", err)
	}
	if string(copiedLog) != "2011-ca-agent-log\n" {
		t.Errorf("copied agent.log = %q, want %q", string(copiedLog), "2011-ca-agent-log\n")
	}
}

func TestInstallSMBFailureCapturesSetupErrUnmountsAndRedactsPassword(t *testing.T) {
	const secretPass = "TopSecretPass999!"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<unattend/>"))
	}))
	defer srv.Close()

	c, err := client.New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	drive := func(l string) string { return filepath.Join(root, l) }
	work := t.TempDir()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	runner := &smbFakeRunner{}
	runner.handler = func(ctx context.Context, name string, args ...string) (string, error) {
		base := strings.ToLower(filepath.Base(name))
		joined := strings.Join(args, " ")
		switch {
		case base == "net.exe" && strings.HasPrefix(joined, "use * "):
			return "Drive Y: is now connected to \\\\10.77.0.1\\share.", nil
		case strings.EqualFold(filepath.Base(name), "setup.exe"):
			panther := filepath.Join(drive("X"), "$WINDOWS.~BT", "Sources", "Panther")
			_ = os.MkdirAll(panther, 0o755)
			_ = os.WriteFile(filepath.Join(panther, "setuperr.log"),
				[]byte("2026-12-10 00:00:01, Error MOUPG CSetupManager::Execute failed 0x80070001\r\n"), 0o644)
			return "", fmt.Errorf("exit status 1 (leaked %s)", secretPass)
		default:
			return "ok", nil
		}
	}

	plan := wire.Plan{
		DeploymentID:  "dep-smb-fail",
		InstallMethod: "smb",
		UnattendURL:   strPtr("/agent/unattend"),
		SMB: &struct {
			UNCPath   *string `json:"uncPath,omitempty"`
			Username  *string `json:"username"`
			Password  *string `json:"password"`
			SetupPath *string `json:"setupPath,omitempty"`
		}{
			UNCPath:   strPtr(`\\10.77.0.1\share`),
			Username:  strPtr("smbuser"),
			Password:  strPtr(secretPass),
			SetupPath: strPtr(`images\win11\setup.exe`),
		},
	}

	env := Env{
		Client: c,
		Run:    runner,
		Log:    logger,
		Work:   work,
		Drive:  drive,
		Report: func(string, int, string) {},
	}

	err = Install(context.Background(), env, plan, disk.Disk{Number: 0})
	if err == nil {
		t.Fatal("expected error from failed setup.exe, got nil")
	}

	// Password must not appear in returned error or logs.
	if strings.Contains(err.Error(), secretPass) {
		t.Errorf("SMB password leaked in error: %v", err)
	}
	if strings.Contains(logBuf.String(), secretPass) {
		t.Errorf("SMB password leaked in logs:\n%s", logBuf.String())
	}

	// setuperr.log must be uploaded via e.Log.
	if !strings.Contains(logBuf.String(), "CSetupManager::Execute failed 0x80070001") {
		t.Errorf("setuperr.log content not logged:\n%s", logBuf.String())
	}

	// Deferred net use unmount must still run.
	cmds := strings.Join(runner.cmds, "\n")
	if !strings.Contains(cmds, "net.exe use Y: /delete /y") {
		t.Errorf("missing unmount command in:\n%s", cmds)
	}
}

func TestInstallSMBCancelledUnmountsShare(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<unattend/>"))
	}))
	defer srv.Close()

	c, err := client.New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	drive := func(l string) string { return filepath.Join(root, l) }
	work := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	runner := &smbFakeRunner{}
	runner.handler = func(cmdCtx context.Context, name string, args ...string) (string, error) {
		base := strings.ToLower(filepath.Base(name))
		joined := strings.Join(args, " ")
		switch {
		case base == "net.exe" && strings.HasPrefix(joined, "use * "):
			return "Drive Z: is now connected to \\\\10.77.0.1\\share.", nil
		case strings.EqualFold(filepath.Base(name), "setup.exe"):
			cancel()
			return "", cmdCtx.Err()
		default:
			return "ok", nil
		}
	}

	plan := wire.Plan{
		DeploymentID:  "dep-smb-cancel",
		InstallMethod: "smb",
		UnattendURL:   strPtr("/agent/unattend"),
		SMB: &struct {
			UNCPath   *string `json:"uncPath,omitempty"`
			Username  *string `json:"username"`
			Password  *string `json:"password"`
			SetupPath *string `json:"setupPath,omitempty"`
		}{
			UNCPath:   strPtr(`\\10.77.0.1\share`),
			Username:  strPtr("smbuser"),
			Password:  strPtr("pw123"),
			SetupPath: strPtr(`images\win11\setup.exe`),
		},
	}

	env := Env{
		Client: c,
		Run:    runner,
		Log:    slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		Work:   work,
		Drive:  drive,
		Report: func(string, int, string) {},
	}

	err = Install(ctx, env, plan, disk.Disk{Number: 0})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("err = %v, want ErrCancelled", err)
	}

	cmds := strings.Join(runner.cmds, "\n")
	if !strings.Contains(cmds, "net.exe use Z: /delete /y") {
		t.Errorf("missing unmount command after cancel in:\n%s", cmds)
	}
}
