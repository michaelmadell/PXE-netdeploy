// Package server implements the admin and agent API defined in api/openapi.yaml.
package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/michaelmadell/pxe-netdeploy/internal/api"
	"github.com/michaelmadell/pxe-netdeploy/internal/backup"
	"github.com/michaelmadell/pxe-netdeploy/internal/bootimage"
	"github.com/michaelmadell/pxe-netdeploy/internal/cas"
	"github.com/michaelmadell/pxe-netdeploy/internal/contentca"
	"github.com/michaelmadell/pxe-netdeploy/internal/events"
	"github.com/michaelmadell/pxe-netdeploy/internal/hostcheck"
	"github.com/michaelmadell/pxe-netdeploy/internal/ipxe"
	"github.com/michaelmadell/pxe-netdeploy/internal/jobs"
	"github.com/michaelmadell/pxe-netdeploy/internal/netsvc"
	"github.com/michaelmadell/pxe-netdeploy/internal/secrets"
	"github.com/michaelmadell/pxe-netdeploy/internal/settings"
	"github.com/michaelmadell/pxe-netdeploy/internal/smbhost"
	"github.com/michaelmadell/pxe-netdeploy/internal/smbtarget"
	"github.com/michaelmadell/pxe-netdeploy/internal/store"
	"github.com/michaelmadell/pxe-netdeploy/internal/uploads"
)

// Server implements api.StrictServerInterface.
//
// Scaffolding note: the embedded interface is nil, so every operation that
// has no method on *Server yet panics when called. Recover turns that into a
// 500 and logs the operation. Implement operations one at a time by adding
// methods below; the compiler checks their signatures against the spec.
type Server struct {
	api.StrictServerInterface

	version  string
	started  time.Time
	settings *settings.Service
	network  *netsvc.Manager
	store    *store.Store
	events   *events.Bus
	content  *cas.Store
	jobs     *jobs.Runner
	uploads  *uploads.Manager
	vault    *secrets.Vault
	backup   *backup.Service
	boot     *bootimage.Service
	ca       *contentca.Authority
	host     settings.HostLister
	caps     capsCache
	agent    agentState
	auth     authState
	dataDir       string
	privs         func() hostcheck.Privileges
	ipxe          *ipxe.Bundle
	smbSyncer     *smbtarget.Syncer
	smbAutoCreate func(context.Context, smbhost.CreateRequest) (smbhost.CreateResult, error)
	smbProbe      func(string) smbhost.Capabilities
}

// Deps are the Server's dependencies. Any may be nil in tests of operations
// that don't use them.
type Deps struct {
	Settings *settings.Service
	Network  *netsvc.Manager
	Store    *store.Store
	Events   *events.Bus
	Content  *cas.Store
	Jobs     *jobs.Runner
	Uploads  *uploads.Manager
	Vault    *secrets.Vault
	Backup   *backup.Service
	Boot     *bootimage.Service
	CA       *contentca.Authority // content HTTPS (ADR 0028); nil: none
	IPXE     *ipxe.Bundle         // HTTP(S) Boot chain (ADR 0032); nil: none
	// Setup is the first-account setup code (ADR 0029); nil once an
	// account exists.
	Setup *SetupCode
	// Dev relaxes the session cookie and Origin check for `just dev`.
	Dev bool
	// DataDir is checked for permissions (Linux, ADR 0030); "" skips it.
	DataDir string
	// Privileges replaces the host probe in tests; nil probes once.
	Privileges    func() hostcheck.Privileges
	Host          settings.HostLister // nil: settings.SystemHost
	SMBAutoCreate func(context.Context, smbhost.CreateRequest) (smbhost.CreateResult, error)
	SMBProbe      func(string) smbhost.Capabilities
}

// New returns a Server.
func New(version string, d Deps) *Server {
	if d.Host == nil {
		d.Host = settings.SystemHost{}
	}
	if d.SMBAutoCreate == nil {
		d.SMBAutoCreate = smbhost.AutoCreate
	}
	if d.SMBProbe == nil {
		d.SMBProbe = smbhost.Probe
	}
	var smbSyncer *smbtarget.Syncer
	if d.Store != nil {
		var sr smbtarget.SecretReader
		if d.Vault != nil {
			sr = vaultShareCredentialReader{vault: d.Vault}
		}
		smbSyncer = smbtarget.NewSyncer(smbtarget.SyncerOptions{
			Store:   d.Store,
			Content: d.Content,
			Secrets: sr,
			Events:  d.Events,
		})
		if d.Jobs != nil && d.Content != nil {
			d.Jobs.Register(smbSyncer.Kind())
		}
	}
	return &Server{version: version, started: time.Now(), settings: d.Settings, network: d.Network,
		store: d.Store, events: d.Events, content: d.Content, jobs: d.Jobs, uploads: d.Uploads, vault: d.Vault, backup: d.Backup, boot: d.Boot,
		ca: d.CA, host: d.Host, auth: authState{dev: d.Dev, setup: d.Setup}, dataDir: d.DataDir, privs: d.Privileges, ipxe: d.IPXE,
		smbSyncer: smbSyncer, smbAutoCreate: d.SMBAutoCreate, smbProbe: d.SMBProbe}
}

// GetHealth reports per-service health from the running listeners, plus
// configuration warnings. Overall status is "degraded" if any service is in
// error.
func (s *Server) GetHealth(ctx context.Context, _ api.GetHealthRequestObject) (api.GetHealthResponseObject, error) {
	h := s.health(ctx)
	if _, ok := principalFrom(ctx); !ok {
		h = publicHealth(h)
	}
	return api.GetHealth200JSONResponse(h), nil
}

// publicHealth is what monitoring sees without signing in (ADR 0029): the
// overall status and each service's status, nothing about the configuration.
func publicHealth(h api.Health) api.Health {
	out := api.Health{Status: h.Status, Services: map[string]api.ServiceHealth{}}
	for k, v := range h.Services {
		out.Services[k] = api.ServiceHealth{Status: v.Status}
	}
	return out
}

// health builds the Health object (GET /system/health, health.updated).
func (s *Server) health(ctx context.Context) api.Health {
	services := map[string]api.ServiceHealth{}
	if s.store != nil {
		pctx, cancel := context.WithTimeout(ctx, time.Second)
		err := s.store.Ping(pctx)
		cancel()
		if err != nil {
			detail := err.Error()
			services["store"] = api.ServiceHealth{Status: api.ServiceHealthStatusError, Detail: &detail}
		} else {
			services["store"] = api.ServiceHealth{Status: api.ServiceHealthStatusOk}
		}
	}
	var storage *api.StorageHealth
	if s.content != nil {
		if ok, detail := s.content.Health(); ok {
			services["storage"] = api.ServiceHealth{Status: api.ServiceHealthStatusOk}
		} else {
			services["storage"] = api.ServiceHealth{Status: api.ServiceHealthStatusError, Detail: &detail}
		}
		pctx, cancel := context.WithTimeout(ctx, time.Second)
		sp, err := s.content.Space(pctx)
		cancel()
		if err == nil {
			storage = &api.StorageHealth{TotalBytes: sp.Total, FreeBytes: sp.Free, ContentBytes: sp.Content, ReserveBytes: sp.Reserve}
			if held, _, err := s.store.UploadBytes(ctx, ""); err == nil {
				storage.UploadBytes = held
			}
		}
	}
	if s.network != nil {
		for name, st := range s.network.Status() {
			services[name] = serviceHealth(st)
		}
	}
	status := api.HealthStatusOk
	for _, h := range services {
		if h.Status == api.ServiceHealthStatusError {
			status = api.HealthStatusDegraded
		}
	}
	out := api.Health{Status: status, Version: &s.version, Services: services, Storage: storage}
	w := s.warnings()
	if storage != nil && storage.FreeBytes < 2*storage.ReserveBytes {
		w = append(w, warning{"storage_low", fmt.Sprintf("The content store has %s free; imports stop at %s.",
			humanBytes(storage.FreeBytes), humanBytes(storage.ReserveBytes))})
	}
	w = append(w, s.secretsWarnings(ctx)...)
	if bh, bw := s.backupHealth(ctx); bh != nil {
		out.Backup = bh
		w = append(w, bw...)
	}
	if len(w) > 0 {
		out.Warnings = &w
	}
	return out
}

func serviceHealth(st netsvc.Status) api.ServiceHealth {
	if len(st.Failures) > 0 {
		fs := make([]api.BindFailure, len(st.Failures))
		msgs := make([]string, len(st.Failures))
		for i, f := range st.Failures {
			fs[i] = api.BindFailure{Interface: f.Interface, Message: f.Message, Port: f.Port, Protocol: api.BindFailureProtocol(f.Protocol)}
			if f.Owner != "" {
				owner := f.Owner
				fs[i].OwnerProcess = &owner
			}
			msgs[i] = f.Detail()
		}
		detail := strings.Join(msgs, "; ")
		return api.ServiceHealth{Status: api.ServiceHealthStatusError, Detail: &detail, BindFailures: &fs}
	}
	if len(st.Running) > 0 {
		detail := strings.Join(st.Running, ", ")
		if st.Note != "" {
			detail += " (" + st.Note + ")"
		}
		return api.ServiceHealth{Status: api.ServiceHealthStatusOk, Detail: &detail}
	}
	if st.Note != "" {
		return disabled(st.Note)
	}
	return disabled("not configured on any interface")
}

// humanBytes renders n in binary units, e.g. "4.8 GiB".
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func disabled(detail string) api.ServiceHealth {
	return api.ServiceHealth{Status: api.ServiceHealthStatusDisabled, Detail: &detail}
}

type warning = struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (s *Server) warnings() []warning {
	if s.settings == nil {
		return nil
	}
	cfg, _ := s.settings.Current()
	var w []warning
	if s.auth.dev {
		w = append(w, warning{"dev_mode", "Started with -dev: the session cookie isn't Secure and the Origin check trusts X-Forwarded-Host. For development only."})
	}
	if s.settings.AdminOverridden() {
		w = append(w, warning{"admin_address_overridden", "The -admin-addr flag replaces the stored admin address; remove it once settings are fixed."})
	}
	if !cfg.BootPrompt.RequirePassword {
		w = append(w, warning{"boot_prompt_password_disabled", "Debug mode: the boot prompt needs no password, so anyone at a network-booted machine can re-image it."})
	} else if cfg.BootPrompt.PasswordHash == "" {
		w = append(w, warning{"boot_prompt_no_password", "No boot prompt password is set: only deployments scheduled through the API can run."})
	}
	if cw := certificateWarning(s.settings.AdminCertificate(), time.Now()); cw != nil {
		w = append(w, *cw)
	}
	if s.ca != nil {
		if cw := contentCAWarning(s.ca.CA(), time.Now()); cw != nil {
			w = append(w, *cw)
		}
	}
	var dd []string
	if s.dataDir != "" {
		dd = hostcheck.DataDir(s.dataDir)
	}
	w = append(w, hostWarnings(cfg, s.privileges(), dd)...)
	w = append(w, httpBootWarnings(cfg, s.ipxe, s.ca != nil && s.ca.CA() != nil)...)
	if len(cfg.Interfaces) > 0 && cfg.BootPrompt.DefaultProfileID == "" {
		w = append(w, warning{"no_default_profile", "No default profile: clients without a profile of their own are not answered."})
	}
	return w
}

// certificateWarning: admin_certificate_expiring within 30 days of the
// admin certificate's expiry, and after it.
func certificateWarning(c *api.CertificateInfo, now time.Time) *warning {
	if c == nil {
		return nil
	}
	renew := "Set a new certificate in Settings."
	if c.Source == api.CertificateInfoSourceGenerated {
		renew = "Restart netdeployd to renew it (a generated certificate is replaced at start within 30 days of expiry), or set your own in Settings."
	}
	day := c.NotAfter.Format("2 January 2006")
	switch left := c.NotAfter.Sub(now); {
	case left <= 0:
		return &warning{"admin_certificate_expiring", "The admin certificate expired on " + day + ". " + renew}
	case left < 30*24*time.Hour:
		return &warning{"admin_certificate_expiring", fmt.Sprintf("The admin certificate expires in %d days (%s). %s", (left+24*time.Hour-1)/(24*time.Hour), day, renew)}
	}
	return nil
}
