package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/michaelmadell/pxe-netdeploy/internal/agent/disk"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/firmware"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/wire"
)

const smbBootManagerFile = `\EFI\Microsoft\Boot\bootmgfw.efi`

var netUseDriveRe = regexp.MustCompile(`(?i)\b([A-Z]):`)

func redactSecrets(s string, secrets []string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}

func redactError(err error, secrets []string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	redacted := redactSecrets(msg, secrets)
	if redacted == msg {
		return err
	}
	return errors.New(redacted)
}

func runRedacted(ctx context.Context, e Env, secrets []string, name string, args ...string) (string, error) {
	if e.stopped() {
		return "", ErrCancelled
	}
	var (
		out string
		err error
	)
	if rr, ok := e.Run.(RedactedRunner); ok {
		out, err = rr.RunRedacted(ctx, secrets, name, args...)
	} else {
		out, err = e.Run.Run(ctx, name, args...)
	}
	return redactSecrets(out, secrets), redactError(err, secrets)
}

func parseNetUseDrive(out string) (string, error) {
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		if m := netUseDriveRe.FindStringSubmatch(line); len(m) == 2 {
			return strings.ToUpper(m[1]) + ":", nil
		}
	}
	return "", errors.New("could not parse mapped drive letter from net use output")
}

// installSMB executes an SMB-based Windows installation via setup.exe /noreboot
// and then applies OS drivers, optional 2023-CA boot manager, unattend cleanup,
// and firmware boot order parity with agent mode.
func installSMB(ctx context.Context, e Env, plan wire.Plan, target disk.Disk) error {
	if plan.SMB == nil || plan.SMB.UNCPath == nil || strings.TrimSpace(*plan.SMB.UNCPath) == "" {
		return errors.New("SMB plan is missing uncPath")
	}

	uncPath := strings.TrimSpace(*plan.SMB.UNCPath)
	var username, password string
	if plan.SMB.Username != nil {
		username = strings.TrimSpace(*plan.SMB.Username)
	}
	if plan.SMB.Password != nil {
		password = *plan.SMB.Password
	}
	setupRel := "setup.exe"
	if plan.SMB.SetupPath != nil && strings.TrimSpace(*plan.SMB.SetupPath) != "" {
		setupRel = strings.TrimSpace(*plan.SMB.SetupPath)
	}
	setupRel = strings.ReplaceAll(strings.TrimLeft(setupRel, `/\`), "/", `\`)

	var secrets []string
	if password != "" {
		secrets = append(secrets, password)
	}

	// 1. Mount the SMB share without logging or leaking the password.
	e.Report(wire.StageApplyingImage, 0, "Mounting SMB share")
	mountArgs := []string{"use", "*", uncPath}
	if username != "" {
		if password != "" {
			mountArgs = append(mountArgs, password)
		}
		mountArgs = append(mountArgs, "/user:"+username)
	}
	mountArgs = append(mountArgs, "/persistent:no")

	mountOut, err := runRedacted(ctx, e, secrets, "net.exe", mountArgs...)
	if err != nil {
		return fmt.Errorf("%s: mount SMB share: %w", wire.StageApplyingImage, redactError(err, secrets))
	}
	drive, err := parseNetUseDrive(mountOut)
	if err != nil {
		return fmt.Errorf("%s: %w", wire.StageApplyingImage, err)
	}
	smbLetter := strings.TrimSuffix(drive, ":")
	e.Log.Info("mounted SMB share", "drive", drive, "unc", uncPath)

	// Always unmount the mapped share, even on setup failure or cancellation.
	defer func() {
		unmountCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, uerr := e.Run.Run(unmountCtx, "net.exe", "use", drive, "/delete", "/y"); uerr != nil {
			e.Log.Warn("unmount SMB share", "drive", drive, "err", redactError(uerr, secrets))
		}
	}()

	if err := checkCancelled(ctx, e); err != nil {
		return err
	}

	// 2. Fetch unattend.xml with ?disk=<N> when configured.
	var unattendPath string
	if plan.UnattendURL != nil && *plan.UnattendURL != "" {
		e.Report(wire.StageApplyingImage, 5, "Fetching unattend file")
		gctx, done := e.transferCtx(ctx)
		diskNum := target.Number
		b, err := e.Client.GetUnattend(gctx, *plan.UnattendURL, &diskNum)
		done()
		if err = e.transferErr(err); err != nil {
			return fmt.Errorf("%s: fetch the unattend file: %w", wire.StageApplyingImage, err)
		}
		if err := os.MkdirAll(e.Work, 0o755); err != nil {
			return fmt.Errorf("%s: create work dir: %w", wire.StageApplyingImage, err)
		}
		unattendPath = filepath.Join(e.Work, "unattend.xml")
		if err := os.WriteFile(unattendPath, b, 0o600); err != nil {
			return fmt.Errorf("%s: write unattend.xml: %w", wire.StageApplyingImage, err)
		}
	}

	// 3. Run setup.exe /noreboot.
	e.Report(wire.StageApplyingImage, 10, "Running Windows Setup from SMB share")
	setupExe := drive + `\` + setupRel
	var setupArgs []string
	if unattendPath != "" {
		setupArgs = append(setupArgs, "/unattend:"+unattendPath)
	}
	setupArgs = append(setupArgs, "/noreboot")

	sctx, done := e.transferCtx(ctx)
	_, err = runRedacted(sctx, e, secrets, setupExe, setupArgs...)
	done()
	if err != nil {
		captureSetupErrLog(e, smbLetter, secrets)
		if errors.Is(err, ErrCancelled) || e.stopped() || ctx.Err() != nil {
			return ErrCancelled
		}
		return fmt.Errorf("%s: setup.exe failed: %w", wire.StageApplyingImage, redactError(err, secrets))
	}
	if err := checkCancelled(ctx, e); err != nil {
		return err
	}
	e.Report(wire.StageApplyingImage, 100, "Windows Setup finished")

	// 4. Locate the installed Windows volume.
	winLetter, winRoot, err := findWindowsDrive(e, smbLetter)
	if err != nil {
		return fmt.Errorf("%s: %w", wire.StageConfiguring, err)
	}
	e.Log.Info("located installed Windows volume", "drive", winLetter+":", "root", winRoot)
	if e.AgentLog != "" {
		defer func() {
			dst := filepath.Join(winRoot, "Windows", "Temp", "netdeploy-agent.log")
			if cerr := CopyFile(e.AgentLog, dst); cerr != nil {
				e.Log.Warn("copy the agent log to the OS", "path", dst, "err", cerr)
			} else {
				e.Log.Info("the agent's log is on the target disk", "path", dst)
			}
		}()
	}

	// 5. Inject OS drivers via DISM.
	if err := addDriversTo(ctx, e, plan, winRoot); err != nil {
		return fmt.Errorf("%s: %w", wire.StageInjectingDrivers, err)
	}
	if err := checkCancelled(ctx, e); err != nil {
		return err
	}

	// 6. Install SetupComplete.cmd unattend cleanup if enabled.
	if plan.Cleanup == nil || plan.Cleanup.RemoveUnattend == nil || *plan.Cleanup.RemoveUnattend {
		e.Report(wire.StageConfiguring, 50, "Installing SetupComplete.cmd")
		sc := filepath.Join(winRoot, "Windows", "Setup", "Scripts", "SetupComplete.cmd")
		if err := os.MkdirAll(filepath.Dir(sc), 0o755); err != nil {
			return fmt.Errorf("%s: %w", wire.StageConfiguring, err)
		}
		if err := os.WriteFile(sc, []byte(setupComplete), 0o644); err != nil {
			return fmt.Errorf("%s: %w", wire.StageConfiguring, err)
		}
	}
	e.Report(wire.StageConfiguring, 100, "Configured")

	// 7. Assign a temporary ESP drive letter so we can optionally write the
	// 2023-CA boot manager and always read the real ESP partition GUID for
	// UEFI boot order management and stale NVRAM cleanup.
	e.Report(wire.StageFinalizing, 0, "Finalizing boot configuration")
	espLetter := pickESPLetter(smbLetter, winLetter)
	assignScript := filepath.Join(e.Work, "esp-assign.txt")
	removeScript := filepath.Join(e.Work, "esp-remove.txt")
	if err := os.MkdirAll(e.Work, 0o755); err != nil {
		return fmt.Errorf("%s: %w", wire.StageFinalizing, err)
	}
	assignContent := fmt.Sprintf("select disk %d\r\nselect partition 1\r\nassign letter=%s\r\nexit\r\n", target.Number, espLetter)
	removeContent := fmt.Sprintf("select disk %d\r\nselect partition 1\r\nremove letter=%s\r\nexit\r\n", target.Number, espLetter)
	if err := os.WriteFile(assignScript, []byte(assignContent), 0o644); err != nil {
		return fmt.Errorf("%s: %w", wire.StageFinalizing, err)
	}
	if err := os.WriteFile(removeScript, []byte(removeContent), 0o644); err != nil {
		return fmt.Errorf("%s: %w", wire.StageFinalizing, err)
	}
	if _, err := e.run(ctx, "diskpart.exe", "/s", assignScript); err != nil {
		return fmt.Errorf("%s: assign temporary ESP letter %s: %w", wire.StageFinalizing, espLetter, err)
	}
	defer func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, rerr := e.Run.Run(rmCtx, "diskpart.exe", "/s", removeScript); rerr != nil {
			e.Log.Warn("remove temporary ESP drive letter", "letter", espLetter, "err", rerr)
		}
	}()
	if plan.BootManager == "windows-uefi-ca-2023" {
		winDir := filepath.Join(winRoot, "Windows")
		if _, err := e.run(ctx, "bcdboot.exe", winDir, "/s", espLetter+":", "/f", "UEFI", "/bootex"); err != nil {
			return fmt.Errorf("%s: bcdboot /bootex: %w", wire.StageFinalizing, err)
		}
	}

	// 8. Apply firmware bootOrderAfterDeploy and remove stale NVRAM entries.
	e.Report(wire.StageFinalizing, 60, "Applying boot order")
	applySMBBootOrder(e, plan, espLetter)
	e.Report(wire.StageFinalizing, 100, "Finalized")
	return nil
}

func checkCancelled(ctx context.Context, e Env) error {
	if e.stopped() || errors.Is(ctx.Err(), context.Canceled) {
		return ErrCancelled
	}
	return ctx.Err()
}

var candidateDriveLetters = []string{
	"C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M",
	"N", "O", "P", "Q", "R", "S", "T", "U", "V", "W", "Y", "Z",
}

func findWindowsDrive(e Env, skipLetter string) (string, string, error) {
	for _, l := range candidateDriveLetters {
		if strings.EqualFold(l, skipLetter) {
			continue
		}
		root := e.drive(l)
		if _, err := os.Stat(filepath.Join(root, "Windows", "System32", "ntoskrnl.exe")); err == nil {
			return l, root, nil
		}
	}
	return "", "", errors.New(`could not locate installed Windows volume (Windows\System32\ntoskrnl.exe not found)`)
}

func pickESPLetter(smbLetter, winLetter string) string {
	for _, l := range []string{disk.SystemLetter, "T", "U", "V", "Y", "Q", "P"} {
		if !strings.EqualFold(l, smbLetter) && !strings.EqualFold(l, winLetter) {
			return l
		}
	}
	return disk.SystemLetter
}

func captureSetupErrLog(e Env, smbLetter string, secrets []string) {
	var candidates []string
	candidates = append(candidates,
		filepath.Join(e.drive("X"), "$WINDOWS.~BT", "Sources", "Panther", "setuperr.log"),
		filepath.Join(e.Work, "setuperr.log"),
	)
	for _, l := range candidateDriveLetters {
		if strings.EqualFold(l, smbLetter) {
			continue
		}
		root := e.drive(l)
		candidates = append(candidates,
			filepath.Join(root, "$WINDOWS.~BT", "Sources", "Panther", "setuperr.log"),
			filepath.Join(root, "Windows", "Panther", "setuperr.log"),
		)
	}
	seen := map[string]bool{}
	for _, p := range candidates {
		if seen[p] {
			continue
		}
		seen[p] = true
		lines := readLogTail(p, 50)
		if len(lines) == 0 {
			continue
		}
		e.Log.Info("captured setuperr.log", "path", p, "lines", len(lines))
		for _, l := range lines {
			e.Log.Error("setuperr.log", "line", redactSecrets(l, secrets))
		}
		return
	}
}

func readLogTail(logPath string, n int) []string {
	f, err := os.Open(logPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	const window = 1 << 20
	if fi, err := f.Stat(); err == nil && fi.Size() > window {
		_, _ = f.Seek(fi.Size()-window, io.SeekStart)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(string(b), "\r", ""), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

func applySMBBootOrder(e Env, plan wire.Plan, espLetter string) {
	openFW := e.Firmware
	if openFW == nil {
		openFW = func() (firmware.Vars, error) { return firmware.Open() }
	}
	v, err := openFW()
	if err != nil {
		e.Log.Warn("boot order", "err", err)
		return
	}

	volPart := e.VolumePartition
	if volPart == nil {
		volPart = firmware.VolumePartition
	}
	presentFn := e.PresentGUIDs
	if presentFn == nil {
		presentFn = func() map[firmware.GUID]bool {
			out := map[firmware.GUID]bool{}
			for g := range disk.PresentGUIDs(disk.List()) {
				out[firmware.GUID(g)] = true
			}
			return out
		}
	}

	var diskEntry *firmware.Entry
	if espLetter != "" {
		if p, perr := volPart(espLetter); perr == nil {
			e.Log.Info("system partition", "number", p.Number, "guid", p.GUID.String(), "start_lba", p.StartLBA, "size_lba", p.SizeLBA)
			if entry, created, eerr := firmware.EnsureDiskEntry(v, "Windows Boot Manager", p, smbBootManagerFile); eerr == nil {
				e.Log.Info("boot entry for the installed system", "entry", entry.Detail(), "created", created)
				diskEntry = &entry
			} else {
				e.Log.Warn("boot order: ensure disk entry", "err", eerr)
			}
		} else {
			e.Log.Warn("boot order: read the system partition", "letter", espLetter, "err", perr)
		}
	}
	present := presentFn()
	if diskEntry == nil {
		if entries, eerr := firmware.Entries(v); eerr == nil {
			if entry, ok := firmware.LocalDisk(entries, present); ok {
				diskEntry = &entry
			}
		}
	}
	if diskEntry != nil {
		if err := firmware.First(v, diskEntry.Number); err != nil {
			e.Log.Warn("boot order: disk first", "err", err)
		}
	}
	if plan.BootOrderAfterDeploy == "network-first" {
		if _, err := firmware.NetworkFirst(v); err != nil {
			e.Log.Warn("boot order: network first", "err", err)
		}
	}
	if len(e.Wiped) > 0 {
		gone := map[firmware.GUID]bool{}
		for _, g := range e.Wiped {
			if !present[firmware.GUID(g)] {
				gone[firmware.GUID(g)] = true
			}
		}
		removed, rerr := firmware.RemoveStale(v, gone)
		for _, rem := range removed {
			e.Log.Info("removed a stale boot entry", "entry", rem.Detail())
		}
		if rerr != nil {
			e.Log.Warn("boot order: remove stale entries", "err", rerr)
		}
	}
}
