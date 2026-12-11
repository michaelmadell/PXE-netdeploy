// Command agent runs inside WinPE and performs a deployment (ADR 0025).
//
// winpeshl.ini (written by the boot image builder) launches only the agent:
//
//  1. drvload the staged drivers (wimlib builds), then wpeinit
//  2. wait for an address and for the disks to settle
//  3. POST /agent/check-in: armed (countdown, then deploy) or locked (the
//     boot prompt: password, profile menu, target disk confirmation)
//  4. fetch the plan, partition, apply the image, add OS drivers,
//     configure, write the boot files
//  5. POST /agent/complete, set the boot order, reboot
//
// A prompt timeout boots the local disk (UEFI BootNext). A failure is
// reported and shown until a key or 10 minutes, then the machine restarts:
// to the prompt, then the disk, never a re-image loop (ADR 0013).
//
// Build for WinPE with `just agent` (dist/) or `just build` (embedded).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/michaelmadell/pxe-netdeploy/internal/agent/client"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/deploy"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/disk"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/firmware"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/sysinfo"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/ui"
	"github.com/michaelmadell/pxe-netdeploy/internal/agent/wire"
)

var version = "dev"

// Config is X:\netdeploy\config.json, written by the boot image builder
// (internal/bootimage.AgentConfig, ADR 0022).
type Config struct {
	ServerURLs []string `json:"serverUrls"`
	InputHash  string   `json:"inputHash"`
	// Drivers are INF paths relative to the config's directory, staged by
	// wimlib builds and loaded with drvload before wpeinit.
	Drivers      []string `json:"drivers"`
	ContentCAPEM string   `json:"contentCaPem"`
}

// agent is one run.
type agent struct {
	cfg    Config
	dir    string // X:\netdeploy
	con    *ui.Console
	logs   *logSink
	log    *slog.Logger
	client *client.Client
	disks  []disk.Disk
}

func main() {
	cfgPath := flag.String("config", `X:\netdeploy\config.json`, "agent config written by the boot image builder")
	flag.Parse()

	a := &agent{dir: filepath.Dir(*cfgPath), con: ui.New("netdeploy " + version)}
	a.logs = newLogSink(filepath.Join(a.dir, "agent.log"), a.con)
	a.log = slog.New(a.logs)
	slog.SetDefault(a.log)
	a.con.Screen("Starting")
	a.log.Info("netdeploy agent starting", "version", version, "console", consoleSize())

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		a.fatal(err)
	}
	a.cfg = cfg
	if inWinPE() {
		a.startWinPE()
	}
	if err := a.run(context.Background()); err != nil {
		a.fatal(err)
	}
}

func loadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	if len(c.ServerURLs) == 0 {
		return Config{}, errors.New("config has no serverUrls")
	}
	return c, nil
}

// inWinPE reports whether the agent runs in WinPE (the system drive is X:).
func inWinPE() bool { return os.Getenv("SystemDrive") == "X:" }

// startWinPE loads staged drivers (wimlib builds), then initialises WinPE
// (PnP, networking), so NIC and storage drivers are present before
// networking starts and before the disks are listed.
func (a *agent) startWinPE() {
	a.con.Screen("Loading drivers and starting the network")
	for _, d := range a.cfg.Drivers {
		inf := filepath.Join(a.dir, d)
		if out, err := exec.Command("drvload.exe", inf).CombinedOutput(); err != nil {
			a.log.Warn("drvload failed", "inf", inf, "err", err, "output", strings.TrimSpace(string(out)))
		} else {
			a.log.Info("driver loaded", "inf", inf)
		}
	}
	if out, err := exec.Command("wpeinit.exe").CombinedOutput(); err != nil {
		a.log.Warn("wpeinit failed", "err", err, "output", strings.TrimSpace(string(out)))
	}
}

func (a *agent) run(ctx context.Context) error {
	// An address, then the disks (storage drivers expose theirs late).
	for start := time.Now(); len(sysinfo.IPv4()) == 0 && time.Since(start) < 60*time.Second; {
		time.Sleep(time.Second)
	}
	a.log.Info("network", "ipv4", sysinfo.IPv4(), "macs", sysinfo.MACs())
	a.disks = disk.Wait(disk.List, 5*time.Second, 60*time.Second)

	res, err := a.checkIn(ctx)
	if err != nil {
		return err
	}
	switch {
	case res.State == "armed" && res.Armed != nil:
		a.con.Screen("Deployment scheduled: " + res.Armed.ProfileName)
		if !a.con.Countdown("Deploying in", time.Duration(res.Armed.CountdownSeconds)*time.Second+time.Second) {
			return a.deploy(ctx, res.Armed.Token.Token, false)
		}
		// A key: the menu instead (a deployment started there supersedes
		// the armed one).
		return a.prompt(ctx, res, false)
	default:
		return a.prompt(ctx, res, true)
	}
}

// checkIn tries each server URL until one answers (for up to 5 minutes).
func (a *agent) checkIn(ctx context.Context) (wire.CheckInResult, error) {
	id := wire.Identity{MACs: sysinfo.MACs(), AgentVersion: version}
	if s, ok := sysinfo.Read(); ok {
		id.Manufacturer, id.Model, id.Serial = nonEmpty(s.Manufacturer), nonEmpty(s.Model), nonEmpty(s.Serial)
		id.SMBIOSUUID = nonEmpty(s.UUID)
	}
	if len(id.MACs) == 0 {
		return wire.CheckInResult{}, errors.New("no network adapter: the boot image may need this machine's NIC driver")
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		for _, u := range a.cfg.ServerURLs {
			c, err := client.New(u)
			if err != nil {
				a.log.Warn("bad server URL", "url", u, "err", err)
				continue
			}
			if strings.HasPrefix(strings.ToLower(u), "https://") {
				// Only the content CA baked into the boot image (ADR 0028).
				if err := c.Trust([]byte(a.cfg.ContentCAPEM), nil); err != nil {
					a.log.Warn("https server URL without a usable content CA; rebuild the boot image", "url", u, "err", err)
					continue
				}
			}
			c.Retries = 1
			a.con.Screen("Checking in with " + u)
			res, err := c.CheckIn(ctx, id)
			if err == nil {
				c.Retries = 0
				a.client = c
				a.log.Info("checked in", "server", u, "client_id", res.ClientID, "state", res.State)
				return res, nil
			}
			a.log.Warn("check-in failed", "server", u, "err", err)
		}
		if time.Now().After(deadline) {
			return wire.CheckInResult{}, fmt.Errorf("no server answered: %s", strings.Join(a.cfg.ServerURLs, ", "))
		}
		time.Sleep(10 * time.Second)
	}
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// prompt is the boot prompt (ADR 0013): password, profile menu, disk
// confirmation. timeoutToDisk: the countdown boots the local disk.
func (a *agent) prompt(ctx context.Context, res wire.CheckInResult, timeoutToDisk bool) error {
	p := res.Prompt
	requirePw, configured, timeout := true, true, 30*time.Second
	if p != nil {
		requirePw, configured, timeout = p.RequirePassword, p.PasswordConfigured, time.Duration(p.TimeoutSeconds)*time.Second
	}
	if !timeoutToDisk {
		timeout = 0
	}
	var unlocked wire.UnlockResult
	for {
		a.con.Screen("This machine is not scheduled for a deployment")
		var pw *string
		switch {
		case !requirePw:
			a.con.Banner("DEBUG MODE: no password is required. Anyone here can re-image this machine.")
			if timeout > 0 && !a.con.Countdown("Press any key for the deployment menu. Booting the local disk in", timeout) {
				return a.bootLocal()
			}
		case !configured:
			a.con.Line("No boot prompt password is set on the server: only deployments scheduled there can run.")
			a.con.Countdown("Booting the local disk in", max(timeout, 10*time.Second))
			return a.bootLocal()
		default:
			a.con.Line("Enter the deployment password to re-image this machine, or wait to boot the local disk.")
			s, ok := a.con.ReadLine("Password: ", true, timeout)
			if !ok {
				return a.bootLocal()
			}
			pw = &s
		}
		u, err := a.client.Unlock(ctx, res.ClientID, pw)
		var ae *client.APIError
		if errors.As(err, &ae) && (ae.Code == "invalid_password" || ae.Code == "too_many_attempts") {
			msg := "Wrong password."
			if ae.RetryAfter > 0 {
				msg = fmt.Sprintf("Too many attempts: wait %s.", ae.RetryAfter)
			}
			a.con.Line(msg)
			a.con.WaitKey(max(ae.RetryAfter, 3*time.Second))
			continue
		}
		if err != nil {
			return fmt.Errorf("unlock: %w", err)
		}
		unlocked = u
		break
	}

	// The profile menu.
	a.con.Screen("Choose what to deploy")
	if len(unlocked.Profiles) == 0 {
		a.con.Line("The server has no profiles.")
		a.con.Countdown("Booting the local disk in", 30*time.Second)
		return a.bootLocal()
	}
	items, def := []string{}, 0
	for i, pr := range unlocked.Profiles {
		label := pr.Name
		if pr.Description != "" {
			label += " - " + pr.Description
		}
		items = append(items, label)
		if unlocked.DefaultProfileID != nil && pr.ID == *unlocked.DefaultProfileID {
			def = i
		}
	}
	items = append(items, "Boot the local disk instead")
	choice, ok := a.con.Menu(items, def)
	if !ok || choice == len(unlocked.Profiles) {
		return a.bootLocal()
	}
	profile := unlocked.Profiles[choice]

	// Confirm the target disk before anything is wiped (auto selection;
	// the plan may name another, checked again in deploy).
	target, err := disk.Select(a.disks, nil)
	a.con.Screen("Deploy " + profile.Name)
	if err != nil {
		a.con.Line("%v", err)
	} else {
		a.con.Line("Everything on %s will be erased.", target)
	}
	if !a.con.Confirm("") {
		return a.bootLocal()
	}
	tok, err := a.client.StartDeployment(ctx, unlocked.SessionToken, profile.ID)
	if err != nil {
		return fmt.Errorf("start the deployment: %w", err)
	}
	return a.deploy(ctx, tok.Token, true)
}

// deploy runs the deployment with its token.
func (a *agent) deploy(ctx context.Context, token string, confirmed bool) error {
	a.client.SetToken(token)
	a.logs.upload(a.client)
	plan, err := a.client.Plan(ctx)
	if err != nil {
		return fmt.Errorf("fetch the plan: %w", err)
	}
	var explicit *int
	if plan.Disk != nil {
		explicit = plan.Disk.TargetDiskIndex
	}
	// A cancel on the server ends stop (ADR 0026): the command in progress
	// finishes, then the agent stops. The server says so in its answer to a
	// progress report, which goes out at least once a minute.
	stopCtx, stop := context.WithCancel(context.Background())
	defer stop()
	var (
		mu   sync.Mutex
		last wire.Progress
	)
	send := func(p wire.Progress) {
		err := a.client.Progress(ctx, p)
		var ae *client.APIError
		if errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Code == "deployment_cancelled" {
			if stopCtx.Err() == nil {
				a.log.Warn("the deployment was cancelled on the server: stopping once the current step's command finishes")
				a.con.Banner("Cancelled on the server: stopping once the current command finishes.")
			}
			stop()
			return
		}
		if err != nil {
			a.log.Warn("progress report failed", "err", err)
		}
	}
	report := func(stage string, pct int, msg string) {
		a.con.Progress("Deploying", stage, pct, msg)
		p := wire.Progress{Stage: stage, Percent: pct, Message: msg}
		mu.Lock()
		last = p
		mu.Unlock()
		send(p)
	}
	keepalive := make(chan struct{})
	defer close(keepalive)
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-keepalive:
				return
			case <-t.C:
				mu.Lock()
				p := last
				mu.Unlock()
				if p.Stage != "" {
					send(p)
				}
			}
		}
	}()
	a.con.SetHeader(header)
	a.log.Info("deployment starting", "deployment_id", plan.DeploymentID, "console", consoleSize())
	report(wire.StageCheckedIn, 0, "Deployment "+plan.DeploymentID)
	a.logFirmware("before the deployment")
	target, err := disk.Select(a.disks, explicit)
	var wiped [][16]byte
	if err == nil {
		a.log.Info("target disk", "disk", target.String(), "explicit", explicit != nil)
		// The partitions diskpart is about to destroy: their boot entries are
		// removed afterwards.
		var perr error
		if wiped, perr = disk.PartitionGUIDs(target.Number); perr != nil {
			a.log.Warn("read the target disk's partitions; stale boot entries stay", "err", perr)
		}
		env := deploy.Env{
			Client:   a.client,
			Run:      deploy.Exec{Log: a.log},
			Log:      a.log,
			Report:   report,
			Work:     a.dir,
			Wiped:    wiped,
			AgentLog: filepath.Join(a.dir, "agent.log"),
			Stop:     stopCtx,
		}
		err = deploy.Install(ctx, env, plan, target)
	}
	if stopCtx.Err() != nil || errors.Is(err, deploy.ErrCancelled) {
		return a.cancelled(ctx, err)
	}
	if err != nil {
		a.log.Error("deployment failed", "err", err)
		// Keep the agent's log with the applied image, if there is one, to
		// read after the restart. SMB mode copies agent.log onto its
		// discovered Windows drive inside deploy.Install.
		if plan.InstallMethod != "smb" {
			if _, serr := os.Stat(`W:\Windows\Temp`); serr == nil {
				if cerr := deploy.CopyFile(filepath.Join(a.dir, "agent.log"), `W:\Windows\Temp\netdeploy-agent.log`); cerr != nil {
					a.log.Warn("copy the agent log to the target disk", "err", cerr)
				} else {
					a.log.Info("the agent's log is on the target disk", "path", `W:\Windows\Temp\netdeploy-agent.log`)
				}
			}
		}
		// Logs first: a finished deployment's token no longer takes them.
		a.logs.flush()
		if cerr := a.client.Complete(ctx, false, err.Error()); cerr != nil {
			a.log.Warn("report the failure", "err", cerr)
		}
		return err
	}

	// Success: the boot order, then report, then reboot (ADR 0025): the
	// boot order's outcome goes into the deployment's logs. SMB mode mounts
	// its own temporary ESP, updates boot order + removes stale entries, and
	// copies agent.log to the discovered Windows volume inside deploy.Install.
	a.log.Info("deployment succeeded", "deployment_id", plan.DeploymentID)
	if plan.InstallMethod != "smb" {
		a.setBootOrder(plan, wiped)
		if err := deploy.CopyFile(filepath.Join(a.dir, "agent.log"), `W:\Windows\Temp\netdeploy-agent.log`); err != nil {
			a.log.Warn("copy the agent log to the OS", "err", err)
		}
	}
	report(wire.StageRebooting, 100, "Done")
	a.logs.flush()
	if err := a.client.Complete(ctx, true, ""); err != nil {
		a.log.Warn("report completion", "err", err)
	}
	a.con.Screen("Deployment finished")
	a.con.Line("Restarting into Windows Setup...")
	time.Sleep(5 * time.Second)
	reboot()
	return nil
}

// cancelled ends a deployment cancelled on the server: no boot order
// change, logs uploaded, the cancel acknowledged, then a restart.
func (a *agent) cancelled(ctx context.Context, err error) error {
	where := "after the last step"
	if err != nil {
		where = err.Error()
	}
	a.log.Warn("deployment stopped: cancelled on the server", "at", where)
	a.logs.flush()
	if cerr := a.client.Complete(ctx, false, "cancelled on the server; stopped: "+where); cerr != nil {
		a.log.Warn("acknowledge the cancel", "err", cerr)
	}
	a.con.Screen("Deployment cancelled")
	a.con.Banner("The deployment was cancelled on the server.")
	a.con.Line("The disk may be partitioned or partly written and won't boot until it is deployed again.")
	if !inWinPE() {
		return nil
	}
	a.con.Line("Press any key to restart (it restarts by itself in 2 minutes).")
	a.con.WaitKey(2 * time.Minute)
	reboot()
	return nil
}

// consoleSize describes the console window and buffer, for logs.
func consoleSize() string {
	if cols, rows, bc, br, ok := ui.Size(); ok {
		return fmt.Sprintf("%dx%d (buffer %dx%d)", cols, rows, bc, br)
	}
	return "not a console"
}

// bootLocal sets BootNext to the local disk's boot manager and reboots, or
// powers off when the disk has none (no loop back into the prompt).
func (a *agent) bootLocal() error {
	a.con.Screen("Booting the local disk")
	a.logFirmware("prompt timeout")
	v, err := firmware.Open()
	if err == nil {
		var entries []firmware.Entry
		if entries, err = firmware.Entries(v); err == nil {
			if e, ok := firmware.LocalDisk(entries, presentGUIDs(a.disks)); ok {
				if err = firmware.SetBootNext(v, e.Number); err == nil {
					a.log.Info("booting the local disk", "entry", e.String())
					time.Sleep(time.Second)
					reboot()
					return nil
				}
			} else {
				err = errors.New("no boot entry on a local disk")
			}
		}
	}
	a.log.Warn("can't boot the local disk", "err", err)
	a.con.Line("This machine has no operating system to boot (%v).", err)
	a.con.Countdown("Shutting down in", 60*time.Second)
	exec.Command("wpeutil.exe", "shutdown").Run()
	return nil
}

// bootManagerFile is where bcdboot puts the boot manager on the system
// partition (either signature).
const bootManagerFile = `\EFI\Microsoft\Boot\bootmgfw.efi`

// setBootOrder applies the profile's bootOrderAfterDeploy after a successful
// install. The installed system's boot entry is made first (disk-first), or
// placed behind the network entries (network-first); bcdboot's entry is used
// when it made one for the new system partition, else the agent writes one.
// Failures are logged, not fatal: the prompt timeout still boots the disk.
func (a *agent) setBootOrder(plan wire.Plan, wiped [][16]byte) {
	a.logFirmware("after bcdboot")
	v, err := firmware.Open()
	if err != nil {
		a.log.Warn("boot order", "err", err)
		return
	}
	p, err := firmware.VolumePartition(disk.SystemLetter)
	if err != nil {
		a.log.Warn("boot order: read the system partition", "err", err)
		return
	}
	a.log.Info("system partition", "number", p.Number, "guid", p.GUID.String(), "start_lba", p.StartLBA, "size_lba", p.SizeLBA)
	e, created, err := firmware.EnsureDiskEntry(v, "Windows Boot Manager", p, bootManagerFile)
	if err != nil {
		a.log.Warn("boot order: boot entry for the installed system", "err", err)
		return
	}
	a.log.Info("boot entry for the installed system", "entry", e.Detail(), "created", created)
	if err := firmware.First(v, e.Number); err != nil {
		a.log.Warn("boot order: disk first", "err", err)
	}
	if plan.BootOrderAfterDeploy == "network-first" {
		if _, err := firmware.NetworkFirst(v); err != nil {
			a.log.Warn("boot order: network first", "err", err)
		}
	}
	// Entries for the partitions this deployment destroyed. A GUID still on
	// some disk (a cloned disk, say) is kept; other disks' entries are never
	// touched.
	present := presentGUIDs(disk.List())
	gone := map[firmware.GUID]bool{}
	for _, g := range wiped {
		if !present[g] {
			gone[g] = true
		}
	}
	removed, err := firmware.RemoveStale(v, gone)
	for _, e := range removed {
		a.log.Info("removed a stale boot entry", "entry", e.Detail())
	}
	if err != nil {
		a.log.Warn("boot order: remove stale entries", "err", err)
	}
	a.logFirmware("after the boot order")
}

// presentGUIDs is disk.PresentGUIDs keyed by firmware.GUID.
func presentGUIDs(disks []disk.Disk) map[firmware.GUID]bool {
	out := map[firmware.GUID]bool{}
	for g := range disk.PresentGUIDs(disks) {
		out[firmware.GUID(g)] = true
	}
	return out
}

// logFirmware logs the UEFI boot variables and entries.
func (a *agent) logFirmware(when string) {
	v, err := firmware.Open()
	if err != nil {
		a.log.Warn("firmware variables", "when", when, "err", err)
		return
	}
	for _, line := range firmware.Dump(v) {
		a.log.Info("firmware: "+line, "when", when)
	}
}

func reboot() { exec.Command("wpeutil.exe", "reboot").Run() }

// fatal shows the error until a key or 10 minutes, then restarts (to the
// prompt, then the disk: no loop).
func (a *agent) fatal(err error) {
	a.log.Error("agent failed", "err", err)
	a.logs.flush()
	a.con.Screen("Deployment failed")
	a.con.Banner(err.Error())
	a.con.Line("The log is in %s.", filepath.Join(a.dir, "agent.log"))
	if !inWinPE() {
		os.Exit(1)
	}
	a.con.Line("Press any key to restart (it restarts by itself in 10 minutes).")
	a.con.WaitKey(10 * time.Minute)
	reboot()
	os.Exit(1)
}
