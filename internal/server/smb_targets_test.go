package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/michaelmadell/pxe-netdeploy/internal/api"
	"github.com/michaelmadell/pxe-netdeploy/internal/cas"
	"github.com/michaelmadell/pxe-netdeploy/internal/events"
	"github.com/michaelmadell/pxe-netdeploy/internal/jobs"
	"github.com/michaelmadell/pxe-netdeploy/internal/secrets"
	"github.com/michaelmadell/pxe-netdeploy/internal/smbhost"
	"github.com/michaelmadell/pxe-netdeploy/internal/store"
)

type smbTestEnv struct {
	st      *store.Store
	content *cas.Store
	vault   *secrets.Vault
	runner  *jobs.Runner
	srv     *Server
	h       http.Handler
}

func newSmbTestEnv(t *testing.T, extra func(*Deps)) *smbTestEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, dir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	content, err := cas.Open(ctx, cas.Options{
		Root:    filepath.Join(dir, "content"),
		Store:   st,
		Reserve: func() int64 { return 0 },
		Logger:  quiet,
	})
	if err != nil {
		st.Close()
		t.Fatal(err)
	}
	vault := secrets.NewVault(st, secrets.NewKeys(dir))
	bus := events.New()
	runner := jobs.New(jobs.Options{
		Store:            st,
		Events:           bus,
		Logger:           quiet,
		ProgressInterval: 10 * time.Millisecond,
		PollInterval:     50 * time.Millisecond,
	})

	deps := Deps{
		Store:   st,
		Events:  bus,
		Content: content,
		Jobs:    runner,
		Vault:   vault,
		DataDir: dir,
	}
	if extra != nil {
		extra(&deps)
	}
	srv := New("test", deps)

	rctx, cancel := context.WithCancel(ctx)
	if err := runner.Start(rctx); err != nil {
		cancel()
		st.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		<-runner.Done()
		st.Close()
	})

	spec, err := api.GetSwagger()
	if err != nil {
		t.Fatal(err)
	}
	validate, err := RequestValidator(spec)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	strict := api.NewStrictHandlerWithOptions(srv, nil, api.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  RequestError,
		ResponseErrorHandlerFunc: ResponseError,
	})
	api.HandlerWithOptions(strict, api.StdHTTPServerOptions{
		BaseURL:          "/api/v1",
		BaseRouter:       mux,
		ErrorHandlerFunc: RequestError,
	})
	h := Recover(validate(mux))
	return &smbTestEnv{st: st, content: content, vault: vault, runner: runner, srv: srv, h: h}
}

func (e *smbTestEnv) seedWindowsImage(t *testing.T, name string, files map[string]string) store.Image {
	t.Helper()
	ctx := context.Background()
	sum := sha256.Sum256([]byte(name + "-iso"))
	isoHash := hex.EncodeToString(sum[:])
	filename := name + ".iso"
	u, err := e.st.CreateUpload(ctx, store.NewUpload{
		Length:    1024,
		Filename:  &filename,
		HashState: []byte("h"),
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	if err := e.st.CheckpointUpload(ctx, u.ID, store.UploadCheckpoint{
		Offset:    1024,
		HashState: []byte("h"),
		SHA256:    &isoHash,
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("CheckpointUpload: %v", err)
	}
	im, _, err := e.st.CreateImageImport(ctx, store.NewImageImport{
		Name:     name,
		UploadID: u.ID,
	}, "image.import")
	if err != nil {
		t.Fatalf("CreateImageImport: %v", err)
	}
	stg, err := e.content.NewStaging("seed-" + im.ID)
	if err != nil {
		t.Fatalf("NewStaging: %v", err)
	}
	for p, body := range files {
		if _, _, err := stg.Add(p, strings.NewReader(body)); err != nil {
			t.Fatalf("Staging.Add(%s): %v", p, err)
		}
	}
	if _, err := stg.Commit(ctx, store.TreeImage, func(ctx context.Context, id string) error {
		return e.st.CompleteImageImport(ctx, im.ID, store.ImportResult{
			Kind:    "windows",
			TreeID:  id,
			Details: json.RawMessage(`{}`),
		})
	}); err != nil {
		t.Fatalf("Staging.Commit: %v", err)
	}
	im, err = e.st.Image(ctx, im.ID)
	if err != nil {
		t.Fatalf("Image: %v", err)
	}
	return im
}

func TestSmbTargetsAPICRUDTestAndSync(t *testing.T) {
	shareDir := t.TempDir()
	autoShareDir := filepath.Join(t.TempDir(), "auto-share")

	e := newSmbTestEnv(t, func(d *Deps) {
		d.SMBProbe = func(dataDir string) smbhost.Capabilities {
			return smbhost.Capabilities{
				CanAutoCreate:    true,
				DefaultSharePath: autoShareDir,
				HostAddresses: []smbhost.HostAddress{
					{Address: "10.77.0.1", InterfaceName: "Ethernet", NetworkCategory: "private"},
				},
			}
		}
		d.SMBAutoCreate = func(ctx context.Context, req smbhost.CreateRequest) (smbhost.CreateResult, error) {
			if req.ShareName == "unsupported" {
				return smbhost.CreateResult{}, smbhost.ErrUnsupportedHost
			}
			if err := os.MkdirAll(req.LocalPath, 0o755); err != nil {
				return smbhost.CreateResult{}, err
			}
			return smbhost.CreateResult{
				UNCPath:   `\\` + req.HostAddress + `\` + req.ShareName,
				LocalPath: req.LocalPath,
				Warnings:  []string{"example warning"},
			}, nil
		}
	})

	// Capabilities includes smb.
	rec, caps := call(e.h, "GET", "/api/v1/system/capabilities", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /system/capabilities: %d %v", rec.Code, caps)
	}
	smbCaps, ok := caps["smb"].(map[string]any)
	if !ok || smbCaps["canAutoCreate"] != true || smbCaps["defaultSharePath"] != autoShareDir {
		t.Fatalf("capabilities.smb = %#v", caps["smb"])
	}

	// Create a share-credential secret and a wrong-kind secret.
	rec, sec := call(e.h, "POST", "/api/v1/secrets", `{"name":"Share Cred","kind":"share-credential","credential":{"username":"netdeploy-smb","password":"secret-password"}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create share secret: %d %v", rec.Code, sec)
	}
	shareSecretID := sec["id"].(string)

	rec, pwSec := call(e.h, "POST", "/api/v1/secrets", `{"name":"Local Admin","kind":"password","value":"admin-pass"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create password secret: %d %v", rec.Code, pwSec)
	}
	pwSecretID := pwSec["id"].(string)

	// Invalid UNC path -> 422.
	if rec, p := call(e.h, "POST", "/api/v1/smb-targets", `{"name":"Bad UNC","uncPath":"not-a-unc","localPath":null,"credentialSecretId":null,"writeCredentialSecretId":null}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid uncPath: %d %v", rec.Code, p)
	}

	// Wrong secret kind -> 422.
	if rec, p := call(e.h, "POST", "/api/v1/smb-targets", `{"name":"Bad Secret","uncPath":"\\\\127.0.0.1\\share","localPath":null,"credentialSecretId":"`+pwSecretID+`","writeCredentialSecretId":null}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("wrong secret kind: %d %v", rec.Code, p)
	}

	// POST /api/v1/smb-targets -> 201 with ETag.
	createBody, _ := json.Marshal(map[string]any{
		"name":                    "Lab Share",
		"uncPath":                 `\\127.0.0.1\netdeploy-images`,
		"localPath":               shareDir,
		"credentialSecretId":      shareSecretID,
		"writeCredentialSecretId": nil,
	})
	rec, created := call(e.h, "POST", "/api/v1/smb-targets", string(createBody))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /smb-targets: %d %v", rec.Code, created)
	}
	if created["etag"] != `"1"` {
		t.Fatalf("created etag = %v, want \"1\"", created["etag"])
	}
	targetID := created["id"].(string)

	// Deleting a secret referenced by an SMB target returns 409 cleanly.
	if rec, p := call(e.h, "DELETE", "/api/v1/secrets/"+shareSecretID, ""); rec.Code != http.StatusConflict || p["code"] != "secret_in_use" {
		t.Fatalf("delete secret in use by smb target: %d %v", rec.Code, p)
	}

	// GET /api/v1/smb-targets.
	rec, list := call(e.h, "GET", "/api/v1/smb-targets", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /smb-targets: %d %v", rec.Code, list)
	}
	items := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("list len = %d, want 1", len(items))
	}

	// PUT /api/v1/smb-targets/{id} with stale If-Match -> 412.
	updateBody, _ := json.Marshal(map[string]any{
		"name":                    "Lab Share Updated",
		"uncPath":                 `\\127.0.0.1\netdeploy-images`,
		"localPath":               shareDir,
		"credentialSecretId":      shareSecretID,
		"writeCredentialSecretId": nil,
	})
	if rec, p := call(e.h, "PUT", "/api/v1/smb-targets/"+targetID, string(updateBody), "If-Match", `"99"`); rec.Code != http.StatusPreconditionFailed {
		t.Fatalf("stale PUT: %d %v", rec.Code, p)
	}

	// PUT /api/v1/smb-targets/{id} with matching If-Match -> 200 with updated ETag.
	rec, updated := call(e.h, "PUT", "/api/v1/smb-targets/"+targetID, string(updateBody), "If-Match", `"1"`)
	if rec.Code != http.StatusOK || updated["name"] != "Lab Share Updated" || updated["etag"] != `"2"` {
		t.Fatalf("PUT /smb-targets/{id}: %d %v", rec.Code, updated)
	}

	// POST /api/v1/smb-targets/{id}/test -> writeOk: true.
	rec, testRes := call(e.h, "POST", "/api/v1/smb-targets/"+targetID+"/test", "")
	if rec.Code != http.StatusOK || testRes["writeOk"] != true {
		t.Fatalf("POST /smb-targets/{id}/test: %d %v", rec.Code, testRes)
	}

	// Seed a Windows image and POST /api/v1/smb-targets/{id}/sync.
	img := e.seedWindowsImage(t, "Windows 11 24H2", map[string]string{
		"setup.exe":           "MZ-setup",
		"sources/install.wim": "MSWIM-data",
	})
	rec, syncRes := call(e.h, "POST", "/api/v1/smb-targets/"+targetID+"/sync", `{"imageId":"`+img.ID+`"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /smb-targets/{id}/sync: %d %v", rec.Code, syncRes)
	}
	jobIDs, ok := syncRes["jobIds"].([]any)
	if !ok || len(jobIDs) != 1 {
		t.Fatalf("syncRes.jobIds = %#v", syncRes["jobIds"])
	}
	waitJob(t, e.h, jobIDs[0].(string), "succeeded")

	// GET /api/v1/smb-targets shows syncedImages with status ready.
	rec, list = call(e.h, "GET", "/api/v1/smb-targets", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /smb-targets after sync: %d %v", rec.Code, list)
	}
	gotTarget := list["items"].([]any)[0].(map[string]any)
	synced := gotTarget["syncedImages"].([]any)
	if len(synced) != 1 {
		t.Fatalf("syncedImages len = %d, want 1: %#v", len(synced), synced)
	}
	s0 := synced[0].(map[string]any)
	if s0["imageId"] != img.ID || s0["imageName"] != "Windows 11 24H2" || s0["status"] != "ready" {
		t.Fatalf("syncedImages[0] = %#v", s0)
	}

	// POST /api/v1/smb-targets/auto-create -> 201 with target + warnings, no password leaked.
	rec, autoRes := call(e.h, "POST", "/api/v1/smb-targets/auto-create",
		`{"name":"Host Share","shareName":"netdeploy-images","username":"netdeploy-smb","password":"SuperSecretPassword!","hostAddress":null,"localPath":null}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /smb-targets/auto-create: %d %v", rec.Code, autoRes)
	}
	if strings.Contains(rec.Body.String(), "SuperSecretPassword!") {
		t.Fatal("plaintext password leaked in auto-create response")
	}
	autoTarget := autoRes["target"].(map[string]any)
	if autoTarget["managed"] != true || autoTarget["uncPath"] != `\\10.77.0.1\netdeploy-images` {
		t.Fatalf("auto-created target = %#v", autoTarget)
	}
	warnings := autoRes["warnings"].([]any)
	if len(warnings) != 1 || warnings[0] != "example warning" {
		t.Fatalf("auto-create warnings = %#v", warnings)
	}

	// POST /api/v1/smb-targets/auto-create when unsupported -> 422 unsupported_host.
	rec, p := call(e.h, "POST", "/api/v1/smb-targets/auto-create",
		`{"name":"Unsupported","shareName":"unsupported","username":"netdeploy-smb","password":"SuperSecretPassword!","hostAddress":null,"localPath":null}`)
	if rec.Code != http.StatusUnprocessableEntity || p["code"] != "unsupported_host" {
		t.Fatalf("unsupported auto-create: %d %v", rec.Code, p)
	}
}

func TestDeleteSmbTargetInUseReturns409(t *testing.T) {
	e := newSmbTestEnv(t, nil)
	ctx := context.Background()
	shareDir := t.TempDir()

	target, err := e.st.CreateSmbTarget(ctx, store.SmbTarget{
		Name:      "In-Use Share",
		UNCPath:   `\\127.0.0.1\inuse`,
		LocalPath: &shareDir,
	})
	if err != nil {
		t.Fatalf("CreateSmbTarget: %v", err)
	}

	img := e.seedWindowsImage(t, "Win11 In-Use", map[string]string{
		"setup.exe":           "MZ-setup",
		"sources/install.wim": "MSWIM-data",
	})
	bi, err := e.st.CreateBootImage(ctx, store.BootImageInput{
		Name: "pe", SourceImageID: img.ID, SourceIndex: 1, Architecture: "x64",
		ServerURLs: []string{"http://x"}, Builder: "auto", Bootmgr: "auto", TFTPBlockSize: 16384, TFTPWindowSize: 16,
	})
	if err != nil {
		t.Fatalf("CreateBootImage: %v", err)
	}

	_, err = e.st.CreateProfile(ctx, store.ProfileInput{
		Name:                 "Win11 SMB Lab",
		Kind:                 store.ProfileWindows,
		BootImageID:          bi.ID,
		InstallImageID:       img.ID,
		EditionIndex:         1,
		InstallMethod:        "smb",
		SMBTargetID:          &target.ID,
		Identity:             json.RawMessage(`{"mode":"none"}`),
		OSDriverGroupIDs:     []string{},
		Variables:            map[string]string{},
		BootOrderAfterDeploy: "disk-first",
	})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	rec, p := call(e.h, "DELETE", "/api/v1/smb-targets/"+target.ID, "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("DELETE in-use target: %d %v", rec.Code, p)
	}
	detail, _ := p["detail"].(string)
	if !strings.Contains(detail, "Win11 SMB Lab") {
		t.Fatalf("409 detail = %q, want it to name profile 'Win11 SMB Lab'", detail)
	}
}

func TestDeleteImageCleansUpSmbSyncRowsWhenShareOffline(t *testing.T) {
	e := newSmbTestEnv(t, nil)
	ctx := context.Background()

	parent := t.TempDir()
	shareDir := filepath.Join(parent, "share")
	if err := os.MkdirAll(shareDir, 0o755); err != nil {
		t.Fatal(err)
	}

	target, err := e.st.CreateSmbTarget(ctx, store.SmbTarget{
		Name:      "Offlineable Share",
		UNCPath:   `\\127.0.0.1\offline`,
		LocalPath: &shareDir,
	})
	if err != nil {
		t.Fatalf("CreateSmbTarget: %v", err)
	}

	img := e.seedWindowsImage(t, "Win11 Offline Test", map[string]string{
		"setup.exe":           "MZ-setup",
		"sources/install.wim": "MSWIM-data",
	})

	// Sync the image to the localPath target.
	rec, syncRes := call(e.h, "POST", "/api/v1/smb-targets/"+target.ID+"/sync", `{"imageId":"`+img.ID+`"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /sync: %d %v", rec.Code, syncRes)
	}
	jobIDs := syncRes["jobIds"].([]any)
	waitJob(t, e.h, jobIDs[0].(string), "succeeded")

	// Verify sync row exists.
	rows, err := e.st.ListSmbTargetImages(ctx, target.ID)
	if err != nil || len(rows) != 1 || rows[0].Status != "ready" {
		t.Fatalf("expected 1 ready sync row before delete, got %+v err=%v", rows, err)
	}

	// Simulate share going offline/unreachable by replacing shareDir with a regular file.
	if err := os.RemoveAll(shareDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shareDir, []byte("offline"), 0o600); err != nil {
		t.Fatal(err)
	}

	// DELETE /api/v1/images/{id} must succeed (204) and clean up smb_target_images rows.
	rec, body := call(e.h, "DELETE", "/api/v1/images/"+img.ID, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /images/{id}: %d %v", rec.Code, body)
	}

	rows, err = e.st.ListSmbTargetImages(ctx, target.ID)
	if err != nil {
		t.Fatalf("ListSmbTargetImages after delete: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 smb_target_images rows after image delete, got %+v", rows)
	}
}

func TestSmbTargetManualLocalPathValidation(t *testing.T) {
	e := newSmbTestEnv(t, nil)
	dataDir := e.srv.dataDir
	contentDir := e.content.Root()
	parentOfData := filepath.Dir(dataDir)

	badPaths := []struct {
		name string
		path string
	}{
		{"relative path", "relative/share"},
		{"newline in path", filepath.Join(t.TempDir(), "bad\npath")},
		{"carriage return in path", filepath.Join(t.TempDir(), "bad\rpath")},
		{"equals dataDir", dataDir},
		{"inside dataDir", filepath.Join(dataDir, "sub")},
		{"parent of dataDir", parentOfData},
		{"equals contentRoot", contentDir},
		{"inside contentRoot", filepath.Join(contentDir, "blobs")},
	}
	for _, tc := range badPaths {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{
				"name":                    "Target " + tc.name,
				"uncPath":                 `\\127.0.0.1\share`,
				"localPath":               tc.path,
				"credentialSecretId":      nil,
				"writeCredentialSecretId": nil,
			})
			rec, p := call(e.h, "POST", "/api/v1/smb-targets", string(body))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("POST /smb-targets (%s): status = %d, want 422 (%v)", tc.name, rec.Code, p)
			}
		})
	}
}

func TestAutoCreateSmbTargetVaultNilAndConflictCleanup(t *testing.T) {
	t.Run("vault nil checked before autoCreate", func(t *testing.T) {
		autoCreateCalled := false
		shareDir := filepath.Join(t.TempDir(), "auto-share")
		e := newSmbTestEnv(t, func(d *Deps) {
			d.Vault = nil
			d.SMBProbe = func(string) smbhost.Capabilities {
				return smbhost.Capabilities{
					CanAutoCreate:    true,
					DefaultSharePath: shareDir,
					HostAddresses:    []smbhost.HostAddress{{Address: "10.77.0.1"}},
				}
			}
			d.SMBAutoCreate = func(context.Context, smbhost.CreateRequest) (smbhost.CreateResult, error) {
				autoCreateCalled = true
				return smbhost.CreateResult{}, nil
			}
		})
		rec, _ := call(e.h, "POST", "/api/v1/smb-targets/auto-create",
			`{"name":"No Vault","shareName":"share","username":"smbuser","password":"SuperSecretPassword!","hostAddress":null,"localPath":null}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if autoCreateCalled {
			t.Fatal("SMBAutoCreate must not be called when vault is nil")
		}
	})

	t.Run("cleans up secret if CreateSmbTarget conflicts", func(t *testing.T) {
		ctx := context.Background()
		shareDir := filepath.Join(t.TempDir(), "auto-share")
		var env *smbTestEnv
		env = newSmbTestEnv(t, func(d *Deps) {
			d.SMBProbe = func(string) smbhost.Capabilities {
				return smbhost.Capabilities{
					CanAutoCreate:    true,
					DefaultSharePath: shareDir,
					HostAddresses:    []smbhost.HostAddress{{Address: "10.77.0.1"}},
				}
			}
			d.SMBAutoCreate = func(ctx context.Context, req smbhost.CreateRequest) (smbhost.CreateResult, error) {
				// Simulate a concurrent writer inserting the same target name
				// after the initial pre-check passed.
				if _, err := env.st.CreateSmbTarget(ctx, store.SmbTarget{
					Name:    "Raced Share",
					UNCPath: `\\10.77.0.1\other`,
				}); err != nil {
					return smbhost.CreateResult{}, err
				}
				return smbhost.CreateResult{
					UNCPath:   `\\10.77.0.1\` + req.ShareName,
					LocalPath: req.LocalPath,
				}, nil
			}
		})
		rec, p := call(env.h, "POST", "/api/v1/smb-targets/auto-create",
			`{"name":"Raced Share","shareName":"share","username":"smbuser","password":"SuperSecretPassword!","hostAddress":null,"localPath":null}`)
		if rec.Code != http.StatusConflict || p["code"] != "smb_target_exists" {
			t.Fatalf("raced auto-create: status = %d %v, want 409 smb_target_exists", rec.Code, p)
		}
		n, err := env.st.CountSecrets(ctx)
		if err != nil {
			t.Fatalf("CountSecrets: %v", err)
		}
		if n != 0 {
			t.Fatalf("CountSecrets = %d, want 0 (orphaned secret must be deleted)", n)
		}
	})
}
