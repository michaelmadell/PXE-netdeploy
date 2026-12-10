# SMB (`setup.exe`) Windows Install Route Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Implement `installMethod: smb` end-to-end so `netdeploy` can stage Windows ISOs to a Windows or Samba share (including one-click Windows auto-create and a Linux CLI helper) and deploy via `setup.exe /unattend:<file> /noreboot` in WinPE with full `windowsPE` unattend pass support.

**Architecture:** `netdeployd` manages SMB targets in SQLite and syncs imported Windows ISO trees from CAS to `<share>/images/<imageId>/` via a queued `smb.sync` job over either a local directory or `go-smb2`. The WinPE agent mounts the share, fetches `unattend.xml?disk=<N>` (with `windowsPE` preserved), runs `setup.exe /noreboot`, captures `setuperr.log` on failure, and runs post-Setup OS driver injection, optional `bcdboot /bootex` (2023 CA), unattend cleanup, and `bootOrderAfterDeploy` enforcement before rebooting.

**Tech Stack:** Go 1.24+, SQLite (`modernc.org/sqlite`), `github.com/cloudsoda/go-smb2`, OpenAPI 3.0 (`oapi-codegen`, `openapi-typescript`, `redocly`), React + TypeScript + Vite (`web/`).

**Spec:** [2026-12-10-smb-setup-install-design.md](../specs/2026-12-10-smb-setup-install-design.md)

## Global Constraints

- `netdeployd` never runs an embedded SMB server (ADR 0007).
- Linux `netdeployd` stays unprivileged (`User=netdeploy`, `NoNewPrivileges=yes`, `ProtectSystem=strict`, ADR 0030); host Samba setup runs only via the offline root CLI helper `sudo netdeployd smb create`.
- Auto-created shares must never live inside `netdeployd`'s private data directory (`0700` on Linux, restricted ACLs on Windows; ADR 0030/0031).
- Plaintext SMB passwords must never be written to server logs, agent logs, or deployment logs.
- `agent`-mode built-in unattend output must remain byte-for-byte identical to `internal/unattend/testdata/builtin/` (ADR 0026/0027).
- Spec changes (ADR 0037 + `api/openapi.yaml` + codegen) land first before implementation.
- No co-author trailers in git commits (per `docs/PROJECT_BRIEF.md`).

## Review Focus

1. **SMB password redaction on failure:** Passwords passed to `net use` or `smbpasswd` must never appear in error strings or deployment logs -> pinned in Tasks 4 & 8.
2. **Interrupted/failed sync leaves no valid manifest:** Cancelling or failing `smb.sync` mid-copy must not write `.netdeploy-manifest.json`, keeping the image unready for deployment -> pinned in Task 3.
3. **`agent`-mode unattend byte parity & custom templates without `windowsPE`:** Adding `windowsPE` to `builtinContent` must leave every `agent` golden file unchanged, and custom templates lacking `windowsPE` must render cleanly in `smb` mode -> pinned in Task 6.
4. **In-use delete protection & offline-share image delete:** Deleting an SMB target used by a profile must return `409 Conflict`; deleting a synced image must succeed and clean up DB rows even if the SMB share is temporarily unreachable -> pinned in Task 5.
5. **Agent cleanup on `setup.exe` failure or cancellation:** On non-zero exit or cancel, the agent must still collect `setuperr.log` (when present), unmount the mapped SMB drive (`net use <drive> /delete /y`), and return an error without rebooting -> pinned in Task 8.

---

## File Structure

- **Spec & Docs:** `docs/adr/0037-smb-setup-install.md`, `docs/adr/README.md`, `api/openapi.yaml`, `internal/api/api.gen.go`, `web/src/api/schema.d.ts`, `README.md`, `CHANGELOG.md`, `docs/user/windows.md`, `docs/dev/running-the-lab.md`
- **Store:** `internal/store/migrations/0017_smb_targets.sql`, `internal/store/smb_targets.go`, `internal/store/smb_targets_test.go`
- **SMB Transport & Sync:** `internal/smbclient/smbclient.go`, `internal/backup/dest.go` (reuse `smbclient`), `internal/smbtarget/writer.go`, `internal/smbtarget/sync.go`, `internal/smbtarget/sync_test.go`
- **Host Auto-Creation:** `internal/smbhost/smbhost.go`, `internal/smbhost/windows.go`, `internal/smbhost/linux.go`, `internal/smbhost/other.go`, `internal/smbhost/smbhost_test.go`, `cmd/netdeployd/smb.go`, `cmd/netdeployd/main.go`
- **Server API:** `internal/server/smb_targets.go`, `internal/server/smb_targets_test.go`, `internal/server/capabilities.go`, `internal/server/server.go`, `internal/server/images.go`, `internal/server/profiles.go`, `internal/server/profilevalidate.go`, `internal/server/agent.go`, `internal/server/unattend.go`
- **Unattend:** `internal/unattend/data.go`, `internal/unattend/builtin.go`, `internal/unattend/template.go`, `internal/unattend/golden_test.go`, `internal/unattend/testdata/builtin/smb-*.xml`
- **WinPE Agent:** `internal/agent/deploy/smb.go`, `internal/agent/deploy/deploy.go`, `internal/agent/deploy/smb_test.go`, `internal/agent/client/client.go`
- **Web UI:** `web/src/pages/settings/SmbTargets.tsx`, `web/src/pages/Settings.tsx`, `web/src/pages/profiles/Profiles.tsx`, `web/src/pages/templates/TemplateEditor.tsx`, `web/src/pages/templates/Reference.tsx`

---

### Task 1: ADR 0037, OpenAPI Spec & Codegen

**Files:**
- Create: `docs/adr/0037-smb-setup-install.md`
- Modify: `docs/adr/README.md`
- Modify: `api/openapi.yaml`
- Regenerate: `internal/api/api.gen.go`, `web/src/api/schema.d.ts`

**Interfaces:**
- Produces: Generated Go API types (`SmbTarget`, `SmbTargetInput`, `SmbTargetAutoCreateInput`, `SmbTargetSyncInput`, `SmbTargetTestResult`, `SmbCapabilities`, updated `AgentDeploymentPlan`, updated `UnattendPreviewInput`) and TypeScript `Schemas` in `web/src/api/schema.d.ts`.

- [ ] **Step 1: Write `docs/adr/0037-smb-setup-install.md` and index it in `docs/adr/README.md`**

Summarize the approved decisions from the spec: managed per-image sync (`localPath` or `go-smb2`), Windows UI auto-create (with Domain/Private SMB-In firewall rule + optional Public-to-Private NIC switch), Linux offline CLI helper `netdeployd smb create` + guided UI, built-in `windowsPE` pass (`EFI -> MSR -> Recovery -> Windows PartitionID=4`), and agent `setup.exe /noreboot` wrapper with post-Setup OS drivers, 2023 CA `bcdboot /bootex`, and `bootOrderAfterDeploy`.

- [ ] **Step 2: Update `api/openapi.yaml`**

Update these definitions:
- `SmbTargetInput`: `name` (required), `uncPath` (required), `localPath` (nullable), `credentialSecretId` (nullable), `writeCredentialSecretId` (nullable).
- `SmbTarget`: `Meta` + `SmbTargetInput` fields + `managed: boolean` + `syncedImages: SmbSyncedImage[]` (`imageId`, `imageName`, `status` enum `[pending, syncing, ready, failed]`, `syncedAt`, `jobId`, `error`).
- Add `POST /smb-targets/auto-create` (`operationId: autoCreateSmbTarget`, input `SmbTargetAutoCreateInput`: `name`, `shareName`, `localPath`, `hostAddress`, `username`, `password`, `setInterfacePrivate`; returns `201` with `{ target: SmbTarget, warnings: string[] }`).
- Add `POST /smb-targets/{smbTargetId}/sync` (`operationId: syncSmbTarget`, input `SmbTargetSyncInput`: `{ imageId?: string }`; returns `202` with `{ jobIds: string[] }`).
- Update `POST /smb-targets/{smbTargetId}/test` response (`SmbTargetTestResult`: `{ ok: boolean, writeOk: boolean, clientReadOk: boolean, message: string, warnings?: string[] }`).
- Update `Capabilities`: add `smb: SmbCapabilities` (`canAutoCreate`, `autoCreateReason`, `defaultSharePath`, `hostAddresses: [{ address, interfaceName, networkCategory }]`).
- Update `GET /agent/deployments/{deploymentId}/unattend`: add optional query parameter `disk` (integer, minimum 0).
- Update `UnattendPreviewInput`: add optional `installMethod` (`$ref: "#/components/schemas/InstallMethod"`, default `agent`).
- Update `AgentDeploymentPlan`: remove `image` from `required` (or make `image` nullable/optional when `installMethod == "smb"`).

- [ ] **Step 3: Run spec lint and codegen**

Run:
```powershell
npm --prefix web run lint:spec
go tool oapi-codegen -config api/oapi-codegen.yaml api/openapi.yaml
npm --prefix web run gen:api
go vet ./...
```
Expected: Redocly lint passes with 0 errors; `internal/api/api.gen.go` and `web/src/api/schema.d.ts` regenerate cleanly; `go vet ./...` passes (fix any compile breaks in `internal/server/` where `AgentDeploymentPlan.Image` changed to pointer if needed).

- [ ] **Step 4: Commit**

```powershell
git add docs/adr/0037-smb-setup-install.md docs/adr/README.md api/openapi.yaml internal/api/api.gen.go web/src/api/schema.d.ts
git commit -m "SMB install: ADR 0037, OpenAPI spec and generated types"
```

---

### Task 2: SQLite Migration & SMB Target Store

**Files:**
- Create: `internal/store/migrations/0017_smb_targets.sql`
- Create: `internal/store/smb_targets.go`
- Test: `internal/store/smb_targets_test.go`

**Interfaces:**
- Produces in `internal/store`:
  - `type SmbTarget struct { ID, Name, UNCPath string; LocalPath, CredentialSecretID, WriteCredentialSecretID *string; Managed bool; Version int; CreatedAt, UpdatedAt time.Time }`
  - `type SmbTargetImage struct { SmbTargetID, ImageID, TreeID, Status string; JobID, Error *string; SyncedAt *time.Time }`
  - `(*Store).ListSmbTargets(ctx) ([]SmbTarget, error)`
  - `(*Store).SmbTarget(ctx, id string) (SmbTarget, error)`
  - `(*Store).CreateSmbTarget(ctx, t SmbTarget) (SmbTarget, error)`
  - `(*Store).UpdateSmbTarget(ctx, t SmbTarget, wantVersion int) (SmbTarget, error)`
  - `(*Store).DeleteSmbTarget(ctx, id string) error`
  - `(*Store).SmbTargetProfiles(ctx, id string) ([]Profile, error)`
  - `(*Store).ListSmbTargetImages(ctx, targetID string) ([]SmbTargetImage, error)`
  - `(*Store).SmbTargetImage(ctx, targetID, imageID string) (SmbTargetImage, error)`
  - `(*Store).UpsertSmbTargetImage(ctx, row SmbTargetImage) error`
  - `(*Store).DeleteSmbTargetImagesByImage(ctx, imageID string) ([]SmbTargetImage, error)`

- [ ] **Step 1: Write failing store tests in `internal/store/smb_targets_test.go`**

```go
func TestSmbTargetsCRUDAndSyncState(t *testing.T) {
	// Create target with localPath + credentialSecretId, verify Get/List/ETag version bump on Update,
	// conflict on stale version, UpsertSmbTargetImage (pending -> syncing -> ready),
	// SmbTargetProfiles returns referencing profiles, DeleteSmbTarget removes target + sync rows.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/store -run TestSmbTargetsCRUDAndSyncState -v`
Expected: FAIL (undefined types/methods).

- [ ] **Step 3: Create `internal/store/migrations/0017_smb_targets.sql` and `internal/store/smb_targets.go`**

`0017_smb_targets.sql` creates:
- `smb_targets` (`id TEXT PRIMARY KEY`, `name TEXT NOT NULL UNIQUE`, `unc_path TEXT NOT NULL`, `local_path TEXT`, `credential_secret_id TEXT`, `write_credential_secret_id TEXT`, `managed INTEGER NOT NULL DEFAULT 0`, `version INTEGER NOT NULL DEFAULT 1`, `created_at TEXT NOT NULL`, `updated_at TEXT NOT NULL`).
- `smb_target_images` (`smb_target_id TEXT NOT NULL REFERENCES smb_targets(id) ON DELETE CASCADE`, `image_id TEXT NOT NULL`, `tree_id TEXT NOT NULL`, `status TEXT NOT NULL`, `job_id TEXT`, `synced_at TEXT`, `error TEXT`, `PRIMARY KEY (smb_target_id, image_id)`).

Implement the CRUD and sync-state methods in `internal/store/smb_targets.go` matching the patterns in `internal/store/profiles.go` (`ErrNotFound`, `ErrConflict`, `ErrPreconditionFailed`).

- [ ] **Step 4: Run tests**

Run: `go test ./internal/store -v`
Expected: PASS (all existing + new migration and SMB target tests pass).

- [ ] **Step 5: Commit**

```powershell
git add internal/store/migrations/0017_smb_targets.sql internal/store/smb_targets.go internal/store/smb_targets_test.go
git commit -m "store: smb_targets and smb_target_images tables and queries"
```

---

### Task 3: Shared SMB Client & Target Sync Engine (`smb.sync` Job)

**Files:**
- Create: `internal/smbclient/smbclient.go`
- Modify: `internal/backup/dest.go` (reuse `internal/smbclient` UNC parsing & `go-smb2` dialer)
- Create: `internal/smbtarget/writer.go`
- Create: `internal/smbtarget/sync.go`
- Test: `internal/smbtarget/sync_test.go`

**Interfaces:**
- Consumes: `store.Store`, `cas.Store`, `jobs.Run`, `events.Bus`.
- Produces:
  - `internal/smbclient`: `ParseUNC(unc string) (host, share, sub string, err error)`, `Dial(ctx, unc string, cred *Credential) (*Share, error)` (wrapping `go-smb2` with `MkdirAll`, `Create`, `Open`, `Remove`, `RemoveAll`, `Close`).
  - `internal/smbtarget`:
    - `const KindSync = "smb.sync"`
    - `type SyncParams struct { SmbTargetID string; ImageID string }`
    - `type Manifest struct { ImageID, TreeID, SetupPath string }`
    - `type Syncer struct { ... }` with `NewSyncer(SyncerOptions) *Syncer`, `Kind() jobs.Kind`, `TestTarget(ctx, t store.SmbTarget, writeCred, readCred *smbclient.Credential) TestResult`, `RemoveImage(ctx, t store.SmbTarget, writeCred *smbclient.Credential, imageID string) error`.

- [ ] **Step 1: Write failing tests in `internal/smbtarget/sync_test.go`**

```go
func TestSyncLocalTargetCopiesTreeAndWritesManifest(t *testing.T) {
	// Seeds CAS with setup.exe + sources/install.wim, runs Syncer against a temp localPath,
	// asserts files exist under images/<imageId>/, .netdeploy-manifest.json has matching treeId and setupPath,
	// and re-running sync with same treeId is a no-op.
}

func TestSyncCancelledLeavesNoManifestAndMarksFailed(t *testing.T) {
	// Cancels context mid-sync; asserts .netdeploy-manifest.json does NOT exist and DB row is not "ready".
}

func TestTestTargetProbesWriteReadDelete(t *testing.T) {
	// Verifies write/read/delete probe succeeds on writable localPath and fails cleanly on missing/read-only path.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/smbtarget -v`
Expected: FAIL (package does not exist).

- [ ] **Step 3: Extract `internal/smbclient/smbclient.go` and update `internal/backup/dest.go`**

Move UNC parsing and `go-smb2` dial/auth logic into `internal/smbclient/smbclient.go` (supporting both authenticated and anonymous/guest dial when `cred == nil`); update `internal/backup/dest.go` to call it without changing backup behavior.

- [ ] **Step 4: Implement `internal/smbtarget/writer.go` and `internal/smbtarget/sync.go`**

- `writer.go`: `Writer` interface (`MkdirAll`, `Create`, `Open`, `Remove`, `RemoveAll`, `Close`) with `openLocal(dir string)` and `openSMB(ctx, unc string, cred *smbclient.Credential)`.
- `sync.go`:
  - `KindSync = "smb.sync"` on `jobs.LaneImport`.
  - Reads existing `<share>/images/<imageId>/.netdeploy-manifest.json`; if `TreeID` matches, marks `ready` immediately.
  - Otherwise wipes `images/<imageId>`, copies every tree entry from CAS reporting byte progress (`0–99%`), locates `setup.exe` (or `sources/setup.exe`), writes `.netdeploy-manifest.json` last, and marks `smb_target_images` as `ready`. On error/cancel, removes partial manifest and records `failed` with error message.
  - `TestTarget`: probes write/read/delete of `.netdeploy-probe-<rand>` via `localPath` (or `go-smb2` with `writeCred`), then attempts read-only `smbclient.Dial` to `t.UNCPath` using `readCred`.

- [ ] **Step 5: Run tests**

Run: `go test ./internal/smbclient ./internal/backup ./internal/smbtarget -v`
Expected: PASS.

- [ ] **Step 6: Commit**

```powershell
git add internal/smbclient internal/backup/dest.go internal/smbtarget
git commit -m "smbtarget: shared SMB client and smb.sync media staging job"
```

---

### Task 4: Host Share Auto-Creation (Windows API + Linux CLI Helper)

**Files:**
- Create: `internal/smbhost/smbhost.go`
- Create: `internal/smbhost/windows.go` (`//go:build windows`)
- Create: `internal/smbhost/linux.go` (`//go:build linux`)
- Create: `internal/smbhost/other.go` (`//go:build !windows && !linux`)
- Test: `internal/smbhost/smbhost_test.go`
- Create: `cmd/netdeployd/smb.go`
- Modify: `cmd/netdeployd/main.go` (dispatch `smb` subcommand alongside `admin`)

**Interfaces:**
- Produces in `internal/smbhost`:
  - `type HostAddress struct { Address, InterfaceName, NetworkCategory string }`
  - `type Capabilities struct { CanAutoCreate bool; AutoCreateReason, DefaultSharePath string; HostAddresses []HostAddress }`
  - `type CreateRequest struct { ShareName, LocalPath, HostAddress, Username, Password string; SetInterfacePrivate bool }`
  - `type CreateResult struct { UNCPath, LocalPath string; Warnings []string }`
  - `Probe(dataDir string) Capabilities`
  - `AutoCreate(ctx context.Context, req CreateRequest) (CreateResult, error)` (Windows elevated; returns `ErrUnsupportedHost` on Linux/other)
  - `CreateLinuxSamba(ctx context.Context, req LinuxCreateRequest) (CreateResult, error)` (used by `sudo netdeployd smb create`)

- [ ] **Step 1: Write failing tests in `internal/smbhost/smbhost_test.go`**

```go
func TestValidateCreateRequestRejectsDataDirAndBadNames(t *testing.T) {
	// Rejects localPath inside dataDir, empty/invalid shareName or username, password < 8 chars.
}

func TestAutoCreateErrorRedactsPassword(t *testing.T) {
	// Injects a failing command runner into AutoCreate / CreateLinuxSamba and asserts
	// the plaintext password never appears in returned errors or command summaries.
}

func TestLinuxSambaConfigRendering(t *testing.T) {
	// Verifies generated /etc/samba/netdeploy.conf has read only = yes, guest ok = no, valid users = <user>,
	// and systemd drop-in has ReadWritePaths=<sharePath>.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/smbhost -v`
Expected: FAIL (package does not exist).

- [ ] **Step 3: Implement `internal/smbhost/*` and `cmd/netdeployd/smb.go`**

- `smbhost.go`: validation (reject `localPath` inside/equal to `dataDir`, validate `shareName`, `username`, `password >= 8`), command runner seam for tests, and password redaction helper.
- `windows.go`:
  - `Probe`: checks elevation (`hostcheck`), lists non-loopback IPv4 interfaces with `Get-NetConnectionProfile` network category (`domain`/`private`/`public`), computes default share path as sibling of `dataDir` (e.g. `filepath.Join(filepath.Dir(dataDir), "netdeploy-share")`).
  - `AutoCreate`: creates directory, creates/updates local user (`New-LocalUser` / `Set-LocalUser`, `PasswordNeverExpires`, `UserCannotChangePassword`, non-admin), sets NTFS ACLs (`SYSTEM`+`Administrators` FullControl, user ReadAndExecute), creates SMB share (`New-SmbShare -ReadAccess <user>`), enables firewall rule `File and Printer Sharing (SMB-In)` on `Domain,Private` profiles only; if selected NIC is `public` and `SetInterfacePrivate` is true, runs `Set-NetConnectionProfile -InterfaceAlias <name> -NetworkCategory Private`, otherwise appends a warning. Passwords are passed via stdin/env to PowerShell, never on the command line or in logs.
- `linux.go` + `cmd/netdeployd/smb.go`:
  - `Probe`: `CanAutoCreate: false`, `AutoCreateReason: "Linux hosts run netdeployd unprivileged; use 'sudo netdeployd smb create' to create a Samba share."`, default path `/srv/netdeploy-share`, lists host IPv4 addresses.
  - `netdeployd smb create`: offline root CLI subcommand (`datalock.Acquire` like `admin.go`), checks root + `smbd`/`smbpasswd`, creates directory (`netdeploy:<group>`, mode `2750`), creates `nologin` user + sets Samba password via `smbpasswd -a -s` stdin, writes `/etc/samba/netdeploy.conf` (and ensures `include = /etc/samba/netdeploy.conf` in `/etc/samba/smb.conf`), reloads `smbd`, writes `/etc/systemd/system/netdeploy.service.d/smb-share.conf` with `ReadWritePaths=<path>` + `systemctl daemon-reload`, stores `share-credential` secret + `SmbTarget` (`managed: true`) in SQLite, preserves `netdeploy:netdeploy` ownership on data dir files.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/smbhost ./cmd/netdeployd -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```powershell
git add internal/smbhost cmd/netdeployd/smb.go cmd/netdeployd/main.go
git commit -m "smbhost: Windows auto-create and Linux 'netdeployd smb create' CLI helper"
```

---

### Task 5: SMB Target HTTP Handlers, Capabilities & Image Cleanup

**Files:**
- Create: `internal/server/smb_targets.go`
- Modify: `internal/server/capabilities.go` (populate `Capabilities.Smb` via `smbhost.Probe`)
- Modify: `internal/server/server.go` (wire `smbtarget.Syncer` job kind and SMB target handlers)
- Modify: `internal/server/images.go` (best-effort remove synced image folders + delete `smb_target_images` rows on image delete)
- Test: `internal/server/smb_targets_test.go`

**Interfaces:**
- Consumes: `store.Store` (Task 2), `smbtarget.Syncer` (Task 3), `smbhost` (Task 4), `secrets` store.
- Produces: Full HTTP API for `/api/v1/smb-targets`, `/api/v1/smb-targets/auto-create`, `/api/v1/smb-targets/{id}`, `/api/v1/smb-targets/{id}/test`, `/api/v1/smb-targets/{id}/sync`, and `Capabilities.smb`.

- [ ] **Step 1: Write failing API tests in `internal/server/smb_targets_test.go`**

```go
func TestSmbTargetsAPICRUDTestAndSync(t *testing.T) {
	// POST /smb-targets -> 201 with ETag; GET list/item; PUT with If-Match;
	// POST /test returns writeOk=true; POST /sync queues smb.sync job and reaches ready.
}

func TestDeleteSmbTargetInUseReturns409(t *testing.T) {
	// Profile referencing target blocks DELETE /smb-targets/{id} with 409 Conflict naming the profile.
}

func TestDeleteImageCleansUpSmbSyncRowsWhenShareOffline(t *testing.T) {
	// Syncs an image, then points/removes localPath so share is offline;
	// DELETE /images/{id} still succeeds (204) and removes smb_target_images rows.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/server -run "TestSmbTargets|TestDeleteSmbTarget|TestDeleteImageCleansUpSmb" -v`
Expected: FAIL (501 Not Implemented / missing handlers).

- [ ] **Step 3: Implement handlers in `internal/server/smb_targets.go` and wire `capabilities.go`, `server.go`, `images.go`**

- Validate `uncPath` via `smbclient.ParseUNC`, validate `credentialSecretId` / `writeCredentialSecretId` exist and are kind `share-credential`.
- `AutoCreateSmbTarget`: calls `smbhost.AutoCreate`, creates the `share-credential` secret, creates the `SmbTarget` (`managed: true`), returns `201` with target + warnings. Returns `422 unsupported_host` on non-Windows/unprivileged hosts.
- `DeleteSmbTarget`: checks `SmbTargetProfiles`; if non-empty, returns `409 Conflict` listing profile names.
- `DeleteImage`: after deleting image DB record, iterates `DeleteSmbTargetImagesByImage` and calls `syncer.RemoveImage` best-effort (logging warnings on offline share without failing the HTTP delete).

- [ ] **Step 4: Run tests**

Run: `go test ./internal/server -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```powershell
git add internal/server/smb_targets.go internal/server/smb_targets_test.go internal/server/capabilities.go internal/server/server.go internal/server/images.go
git commit -m "server: /smb-targets API, auto-create, sync, test, and capabilities"
```

---

### Task 6: Unattend `windowsPE` Pass & Template Data

**Files:**
- Modify: `internal/unattend/data.go` (add `DiskIndex int`, `EditionIndex int`)
- Modify: `internal/unattend/builtin.go` (add `{{- if eq .InstallMethod "smb"}}` `<settings pass="windowsPE">` block)
- Modify: `internal/unattend/template.go` (ensure `Render` passes `DiskIndex`/`EditionIndex` and keeps `windowsPE` when `InstallMethod == "smb"`)
- Modify: `internal/server/unattend.go` (accept `installMethod` on preview; pass `?disk=` on agent unattend fetch)
- Create: `internal/unattend/testdata/builtin/smb-local.xml`, `internal/unattend/testdata/builtin/smb-none.xml`
- Modify: `internal/unattend/golden_test.go`

**Interfaces:**
- Produces: `unattend.Input{..., DiskIndex int, EditionIndex int}` and `builtinContent` rendering UEFI GPT `EFI (260 MB) -> MSR (16 MB) -> Recovery (1024 MB) -> Windows (<Extend>true</Extend>, PartitionID="4")` in `smb` mode while keeping `agent` mode byte-for-byte unchanged.

- [ ] **Step 1: Write failing tests in `internal/unattend/golden_test.go` and `internal/unattend/template_test.go`**

```go
func TestBuiltinSMBRendersWindowsPEPass(t *testing.T) {
	// Renders builtin with InstallMethod="smb", DiskIndex=1, EditionIndex=6;
	// asserts valid XML, windowsPE pass present with DiskID="1", PartitionID="4" (<Extend>true</Extend>),
	// /IMAGE/INDEX = 6, and matches testdata/builtin/smb-local.xml.
}

func TestCustomTemplateWithoutWindowsPERendersInSMBMode(t *testing.T) {
	// Renders a custom template containing only specialize+oobeSystem with InstallMethod="smb";
	// asserts no error and valid XML output.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/unattend -v`
Expected: FAIL (`windowsPE` pass missing / `DiskIndex` undefined).

- [ ] **Step 3: Update `internal/unattend/data.go`, `builtin.go`, `template.go`, and `internal/server/unattend.go`**

- Add `DiskIndex` and `EditionIndex` to `Input` and `Data`.
- In `builtin.go`, prepend `{{- if eq .InstallMethod "smb"}}` `<settings pass="windowsPE">...</settings>` (with `Microsoft-Windows-International-Core-WinPE` and `Microsoft-Windows-Setup` using `EFI -> MSR -> Recovery -> Windows PartitionID="4"`) right after `<unattend ...>`, ensuring zero whitespace change when `InstallMethod != "smb"`.
- In `internal/server/unattend.go` and `internal/server/agent.go`: parse optional `disk` query param on `GET /agent/deployments/{id}/unattend` into `unattend.Input.DiskIndex` and populate `EditionIndex` from the deployment's profile snapshot; wire `installMethod` on preview endpoints.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/unattend ./internal/server -v`
Expected: PASS — all existing `testdata/builtin/*.xml` agent golden tests pass untouched, plus new `smb` golden and custom-template tests pass.

- [ ] **Step 5: Commit**

```powershell
git add internal/unattend internal/server/unattend.go internal/server/agent.go
git commit -m "unattend: windowsPE pass for smb mode, DiskIndex and EditionIndex"
```

---

### Task 7: Profile Validation, Arming & Agent SMB Plan

**Files:**
- Modify: `internal/server/profiles.go` (remove `not_implemented` block for `installMethod: smb`; auto-queue `smb.sync` when saving an SMB profile whose image isn't `ready`)
- Modify: `internal/server/profilevalidate.go` (validate `smbTargetId` exists, ISO has `setup.exe`, and report `smb_image_not_synced` / `smb_image_syncing`)
- Modify: `internal/server/agent.go` (`buildPlan` supports `api.InstallMethodSmb`, decrypts client `share-credential`, populates `plan.Smb`, sets `unattendDestination: setup-argument`, refuses start if image not `ready` on target)
- Test: `internal/server/profiles_test.go`, `internal/server/agent_test.go`

**Interfaces:**
- Consumes: `store.SmbTarget`, `store.SmbTargetImage`, `smbtarget.KindSync`, `secrets`.
- Produces: Working `POST/PUT /profiles` with `installMethod: smb`, `POST /profiles/{id}/validate`, and `GET /agent/deployments/{id}/plan` returning `installMethod: "smb"` with `smb: { uncPath, username, password, setupPath }`.

- [ ] **Step 1: Write failing tests in `internal/server/profiles_test.go` and `internal/server/agent_test.go`**

```go
func TestSMBProfileCreateValidateAndAutoSync(t *testing.T) {
	// Creates SMB target + Windows image, saves profile with installMethod="smb" + smbTargetId;
	// asserts 201, smb.sync job queued, validate reports not synced until job completes, then ok=true.
}

func TestAgentPlanForSMBDeployment(t *testing.T) {
	// Arms deployment for ready SMB profile, checks in, fetches plan;
	// asserts installMethod=="smb", unattendDestination=="setup-argument",
	// smb.uncPath, smb.username, smb.password, smb.setupPath populated, and unattend?disk=2 renders DiskID="2".
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/server -run "TestSMBProfile|TestAgentPlanForSMB" -v`
Expected: FAIL (`not_implemented`).

- [ ] **Step 3: Update `profiles.go`, `profilevalidate.go`, and `agent.go`**

- Remove the `not_implemented` guard for `in.InstallMethod == "smb"` in `profiles.go`; verify `smbTargetId` exists and enqueue `smb.sync` if `smb_target_images` is missing or not `ready`.
- In `profilevalidate.go`: check `smbTargetId` exists, image tree contains `setup.exe` or `sources/setup.exe`, and `smb_target_images.status == "ready"`.
- In `agent.go` `buildPlan`: handle `api.InstallMethodSmb` by looking up `SmbTarget` and `SmbTargetImage` (must be `ready`), reading `.netdeploy-manifest.json` or stored `setupPath` (`images/<imageId>/setup.exe`), decrypting `CredentialSecretID` (if set), setting `plan.Smb` and `plan.UnattendDestination = setup-argument`, and keeping `OSDrivers`, `Cleanup`, `BootOrderAfterDeploy`, and `BootManager` populated identically to `agent` mode.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/server -v`
Expected: PASS.

- [ ] **Step 5: Commit**

```powershell
git add internal/server/profiles.go internal/server/profilevalidate.go internal/server/agent.go internal/server/profiles_test.go internal/server/agent_test.go
git commit -m "server: enable smb profiles, validation, auto-sync, and agent SMB plan"
```

---

### Task 8: WinPE Agent `smb` Execution (`setup.exe /noreboot`)

**Files:**
- Create: `internal/agent/deploy/smb.go`
- Modify: `internal/agent/deploy/deploy.go` (route `plan.InstallMethod == "smb"` to `installSMB`)
- Modify: `internal/agent/client/client.go` (helper to append `?disk=<N>` when fetching `UnattendURL` in `smb` mode)
- Test: `internal/agent/deploy/smb_test.go`

**Interfaces:**
- Consumes: `wire.Plan` (`InstallMethod == "smb"`, `SMB`, `UnattendURL`, `OSDrivers`, `Cleanup`, `BootOrderAfterDeploy`, `BootManager`), `internal/agent/disk`, `internal/agent/firmware`.
- Produces: `installSMB(ctx context.Context, e Env, plan wire.Plan, target disk.Disk) error` in `internal/agent/deploy/smb.go`.

- [ ] **Step 1: Write failing tests in `internal/agent/deploy/smb_test.go`**

```go
func TestInstallSMBHappyPathWithDriversAnd2023CA(t *testing.T) {
	// Uses mocked Env.Run: asserts net use mount, unattend fetch with ?disk=1,
	// setup.exe /unattend:<path> /noreboot, DISM /Add-Driver on discovered Windows volume,
	// bcdboot /bootex on ESP for windows-uefi-ca-2023, SetupComplete.cmd written,
	// firmware boot order applied, and deferred net use /delete /y called.
}

func TestInstallSMBFailureCapturesSetupErrUnmountsAndRedactsPassword(t *testing.T) {
	// Mock setup.exe exits 1 and writes setuperr.log; asserts setuperr.log lines uploaded via e.Log,
	// net use /delete /y still runs, and SMB password never appears in logs or returned error.
}

func TestInstallSMBCancelledUnmountsShare(t *testing.T) {
	// Cancels context during setup.exe; asserts ErrCancelled returned and net use /delete /y ran.
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/agent/deploy -run TestInstallSMB -v`
Expected: FAIL (`install method "smb" isn't supported by this agent`).

- [ ] **Step 3: Implement `internal/agent/deploy/smb.go`, wire `deploy.go` and `client.go`**

- Mount share with `net use * <uncPath> [/user:<user> <pass>] /persistent:no` (custom redacted runner so password is never logged), parse drive letter from stdout, and `defer` `net use <drive> /delete /y`.
- Fetch `plan.UnattendURL` with `?disk=<target.Number>` to `<e.Work>\unattend.xml` (if set).
- Run `<drive>\<setupPath>` with `/noreboot` (plus `/unattend:<work>\unattend.xml` if fetched); report `StageApplyingImage`.
- On non-zero exit: read tail (up to 64 KB) of `setuperr.log` from `X:\$WINDOWS.~BT\Sources\Panther\setuperr.log` or `<winDrive>\$WINDOWS.~BT\Sources\Panther\setuperr.log` and send via `e.Log` before returning the error.
- On exit 0: locate installed Windows drive (scan mounted drives for `Windows\System32\ntoskrnl.exe`), run existing `addDrivers` if `len(plan.OSDrivers) > 0`, run `bcdboot <win>\Windows /s <esp>: /f UEFI /bootex` via temporary ESP letter if `plan.BootManager == "windows-uefi-ca-2023"`, write `SetupComplete.cmd` if `plan.Cleanup.RemoveUnattend`, and apply `BootOrderAfterDeploy` via `internal/agent/firmware`.

- [ ] **Step 4: Run tests and verify cross-compile of Windows agent**

Run:
```powershell
go test ./internal/agent/... -v
$env:GOOS='windows'; $env:GOARCH='amd64'; go build ./cmd/agent
```
Expected: All tests PASS and Windows agent binary builds cleanly.

- [ ] **Step 5: Commit**

```powershell
git add internal/agent/deploy/smb.go internal/agent/deploy/deploy.go internal/agent/deploy/smb_test.go internal/agent/client/client.go
git commit -m "agent: SMB install method via setup.exe /noreboot with post-setup parity"
```

---

### Task 9: Web UI — SMB Targets, Profiles & Template Preview

**Files:**
- Create: `web/src/pages/settings/SmbTargets.tsx`
- Modify: `web/src/pages/Settings.tsx` (add `SMB targets` tab under Settings)
- Modify: `web/src/pages/profiles/Profiles.tsx` (enable `Install method: Agent | SMB` selector, `SMB target` dropdown, sync status badge & Sync button)
- Modify: `web/src/pages/templates/TemplateEditor.tsx` (add `agent` / `smb` preview toggle)
- Modify: `web/src/pages/templates/Reference.tsx` (document `.DiskIndex`, `.EditionIndex`, and `windowsPE` behavior in `smb` mode)

**Interfaces:**
- Consumes: Generated `Schemas` in `web/src/api/schema.d.ts` (Task 1) and `/api/v1/smb-targets/*` + `/api/v1/system/capabilities` (Task 5).

- [ ] **Step 1: Build `web/src/pages/settings/SmbTargets.tsx` and wire into `Settings.tsx`**

- Target list with UNC path, write mode (`Local path` vs `Remote SMB`), `Managed` badge, per-image sync status badges, Test button (showing `writeOk`, `clientReadOk`, warnings), Sync button, Edit, and Delete (noting OS share/user remain on host when deleting a managed target).
- **Windows host (`capabilities.smb.canAutoCreate`):** "Create share on this host" button opening a form with Share name, Folder path (pre-filled `defaultSharePath`), Host IP selector showing each NIC's `networkCategory` (`Domain`/`Private`/`Public`) with a warning + optional "Switch this adapter to Private" checkbox when `Public`, Username (`netdeploy-smb`), and Password (with random generator). Submits `POST /smb-targets/auto-create` and refreshes the list.
- **Linux host (`!capabilities.smb.canAutoCreate`):** "Add SMB target" form + collapsible "Create a Samba share on this host" panel showing the pre-filled `sudo netdeployd smb create ...` command with a copy button and a manual `smb.conf` snippet.

- [ ] **Step 2: Update `Profiles.tsx`, `TemplateEditor.tsx`, and `Reference.tsx`**

- In `Profiles.tsx`: expose `Install method` (`Agent (DISM over HTTP)` vs `SMB (setup.exe)`) for Windows profiles; when `smb`, require `SMB target` dropdown (with link to Settings → SMB targets if empty) and show synced image status.
- In `TemplateEditor.tsx`: add `Install method` toggle (`agent` / `smb`) to live preview so admins can inspect the rendered `windowsPE` pass.
- In `Reference.tsx`: document `.DiskIndex`, `.EditionIndex`, and `.InstallMethod` (`agent` vs `smb`).

- [ ] **Step 3: Typecheck and build the frontend**

Run:
```powershell
npm --prefix web run typecheck
npm --prefix web run build
```
Expected: `tsc -b` and `vite build` exit 0 with no errors.

- [ ] **Step 4: Commit**

```powershell
git add web/src/pages/settings/SmbTargets.tsx web/src/pages/Settings.tsx web/src/pages/profiles/Profiles.tsx web/src/pages/templates/TemplateEditor.tsx web/src/pages/templates/Reference.tsx
git commit -m "web: SMB targets settings, Windows auto-create UI, Linux helper, SMB profiles and preview"
```

---

### Task 10: Documentation, Lab Guide & Full Verification

**Files:**
- Modify: `README.md` (remove `setup.exe/SMB` from Known limitations; mention SMB install option)
- Modify: `CHANGELOG.md` (add `setup.exe`/SMB install route entry)
- Modify: `docs/user/windows.md` (document SMB install method, Windows auto-create, and Linux `netdeployd smb create`)
- Modify: `docs/dev/running-the-lab.md` (add SMB `setup.exe` lab test checklist: built-in `windowsPE`, custom `windowsPE`, failure `setuperr.log`, `network-first` boot order, and Windows 11 24H2+ verification)

- [ ] **Step 1: Update user and developer documentation**

Update `README.md`, `CHANGELOG.md`, `docs/user/windows.md`, and `docs/dev/running-the-lab.md`.

- [ ] **Step 2: Run full project verification suite**

Run:
```powershell
npm --prefix web run lint:spec
go vet ./...
go test ./...
npm --prefix web run typecheck
npm --prefix web run build
```
Expected: All commands exit 0 with zero errors or failing tests.

- [ ] **Step 3: Commit**

```powershell
git add README.md CHANGELOG.md docs/user/windows.md docs/dev/running-the-lab.md
git commit -m "docs: document SMB setup.exe install route and lab verification steps"
```
