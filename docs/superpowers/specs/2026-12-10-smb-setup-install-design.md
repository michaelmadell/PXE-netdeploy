# SMB (`setup.exe`) Windows Install Route — Design

**Date:** 2026-12-10  
**Status:** Approved  
**Related ADRs:** ADR 0007 (Agent & SMB install methods), ADR 0021 (Secrets storage), ADR 0022 (Boot images), ADR 0025 (Agent), ADR 0026 (Deployments), ADR 0027 (Unattend templates), ADR 0030 (Linux hosts), ADR 0031 (Packaging)

---

## 1. Intent and Why

`netdeploy` currently deploys Windows 11 exclusively via `installMethod: agent`, where the WinPE agent partitions the disk, downloads `install.wim`/`install.esd` over HTTP, applies it with DISM, writes `Windows\Panther\unattend.xml` (with the `windowsPE` pass stripped), and configures boot files directly.

Adding `installMethod: smb` provides an optional, native Windows Setup (`setup.exe`) route akin to classic WDS/MDT deployments. Its main practical value is compatibility with full `autounattend.xml` workflows—including the `windowsPE` configuration pass (custom disk layouts, PE-stage `RunSynchronous` commands, Setup UI/locale behavior, and interactive Setup when `windowsPE` is omitted)—while still fitting cleanly into `netdeploy`'s profiles, secrets, live deployment tracking, OS driver groups, and `bootOrderAfterDeploy` controls.

---

## 2. Goals, Non-Goals, and Anti-Goals

### Goals
- Support `installMethod: smb` end-to-end across the API, server, database, WinPE agent, unattend renderer, and web UI.
- Stage imported Windows ISO trees onto an existing SMB share (either via a local filesystem path or remotely over SMB via `go-smb2`), tracked per image so deployments start without waiting for a 5–6 GB copy.
- Make setup frictionless on the `netdeploy` host itself:
  - **Windows host:** one-click auto-creation from the UI (creates a dedicated local read-only account, share folder, Windows SMB share, `share-credential` secret, and pre-populated SMB target).
  - **Linux host:** UI support for connecting to any existing share + guided Samba instructions, **and** an elevated CLI helper (`sudo netdeployd smb create ...`) that configures Samba, systemd write access, the secret, and the SMB target in the database.
- Preserve the `windowsPE` pass in unattend templates for `smb` mode, and add a `windowsPE` pass to the built-in template when `InstallMethod == "smb"` without changing `agent` mode output by a single byte.
- Wrap `setup.exe /noreboot` in the WinPE agent so `netdeployd` retains accurate success/failure reporting, `setuperr.log` capture on failure, OS driver group injection, and `bootOrderAfterDeploy` enforcement.

### Non-Goals
- Running an embedded SMB server inside `netdeployd` (explicitly ruled out by ADR 0007).
- Changing or regressing the default `agent` (DISM over HTTP) install path.
- Supporting Linux OS deployments over SMB.
- Supporting multi-edition or split-WIM (`install.swm`) customization beyond what `setup.exe` and the imported ISO tree already provide.

### Anti-Goals
- Weakening Linux daemon sandboxing (`User=netdeploy`, `NoNewPrivileges=yes`, `ProtectSystem=strict` in ADR 0030) to let `netdeployd` edit `/etc/samba/smb.conf` at runtime.
- Weakening `netdeployd`'s private data directory permissions (`0700` on Linux, restricted ACLs on Windows) by sharing the CAS or data directory directly over SMB.
- Logging plaintext SMB passwords in server logs, agent logs, or deployment logs.

---

## 3. Constraints

- **ADR 0007:** `netdeployd` writes content to an existing Windows or Samba share and stores its credentials (`share-credential` secret); it does not run an SMB server.
- **ADR 0021:** Share credentials are stored as encrypted `share-credential` secrets (already supported by the secrets store and backup system).
- **ADR 0022:** WinPE boot images built by `netdeploy` use the existing WinPE environment (with `agent.exe` launched via `winpeshl.ini`). `setup.exe` is executed from the mounted SMB share, not from `X:\sources\setup.exe`.
- **ADR 0027:** One unattend template renders for both `agent` and `smb` modes. `agent` mode strips `windowsPE` after rendering; `smb` mode keeps `windowsPE`. Built-in template output for `agent` mode must remain byte-for-byte identical to `internal/unattend/testdata/builtin/`.
- **ADR 0030 / 0031:** On Linux, `netdeployd` runs unprivileged with `ProtectSystem=strict`; writing to a local share directory outside `/var/lib/netdeploy` requires a systemd `ReadWritePaths=` drop-in. On Windows, `netdeployd` runs as an elevated Windows service (`LocalSystem`), and its data directory has private ACLs—auto-created shares must live in a separate directory with explicit read-only ACLs for the share account.
- **Existing CAS layout:** `internal/imports/images.go` already extracts every regular file of an imported Windows ISO (including `setup.exe`, `sources/setup.exe`, and `sources/install.wim|esd`) into CAS as a content-addressed tree.
- **Project workflow:** Implementation starts by adding ADR 0037 and updating `api/openapi.yaml` (and regenerating `internal/api/api.gen.go`) before implementing server, agent, and UI changes.

---

## 4. Approaches Considered

### Approach A — Managed per-image sync to local path *or* remote SMB via `go-smb2` (Selected)
- `SmbTarget` supports writing either to a `localPath` (fast local copy when the share is on the `netdeployd` host) or remotely over SMB via `go-smb2` (reusing the pattern in `internal/backup/dest.go` when targeting a NAS/file server).
- Each Windows image used by an SMB profile is synced once to `<share>/images/<imageId>/` via a queued background job (`smb.sync`), verified by a manifest file storing the image's CAS tree ID/hash.
- **Trade-offs:** Consumes ~5–6 GB on the share per Windows image used in SMB mode, but gives zero copy delay at deployment time (crucial for interactive WinPE boot-prompt deployments), works with both local and remote shares, and preserves CAS directory isolation.

### Approach B — On-demand staging at arming / deployment start
- Copy the image tree to the share only when a deployment is armed or started.
- **Trade-offs:** Saves idle share disk space, but adds a multi-minute copy stall when deploying and breaks/stalls boot-prompt deployments where the client is already waiting in WinPE.

### Approach C — Local-path-only hardlinks from CAS
- Require `localPath` on the same volume as CAS and hardlink CAS blobs into `<localPath>/images/<imageId>/`.
- **Trade-offs:** Instant and zero extra disk space, but cannot target remote SMB shares or separate volumes, and conflicts with `netdeployd`'s private CAS file permissions.

**Decision:** Approach A was chosen because it supports boot-prompt deployments without stalling, works with both host-local and remote NAS/file-server shares, and respects `netdeployd`'s data-directory security model.

---

## 5. Architecture & Detailed Design

### 5.1 API & Schema Changes (`api/openapi.yaml` + ADR 0037)

Refine the existing draft `/smb-targets` and `AgentDeploymentPlan` definitions in `api/openapi.yaml`:

- **`SmbTargetInput` / `SmbTarget`:**
  - `name` (required, string, unique display name)
  - `uncPath` (required, string, e.g. `\\10.77.0.1\netdeploy-images` — UNC path clients connect to)
  - `localPath` (optional, nullable string — local filesystem path where `netdeployd` writes content; when null, `netdeployd` writes remotely to `uncPath` over SMB via `go-smb2`)
  - `credentialSecretId` (optional, nullable string — `share-credential` secret used by WinPE clients to mount `uncPath` read-only)
  - `writeCredentialSecretId` (optional, nullable string — `share-credential` secret used by `netdeployd` when `localPath` is null and the server needs a read-write account distinct from the client read-only account; defaults to `credentialSecretId` if omitted)
  - `managed` (read-only boolean on `SmbTarget` — true if created by auto-create / CLI helper)
  - `syncedImages` (read-only array on `SmbTarget` — list of `{ imageId, imageName, status, syncedAt, jobId, error }`)
- **Endpoints:**
  - `GET /smb-targets`, `POST /smb-targets`, `PUT /smb-targets/{smbTargetId}`, `DELETE /smb-targets/{smbTargetId}` (returns `409 Conflict` if referenced by any profile)
  - `POST /smb-targets/{smbTargetId}/test` — verifies server write/read/delete access (via `localPath` or `go-smb2`) and verifies client read access to `uncPath` via `go-smb2` using `credentialSecretId` (when reachable).
  - `POST /smb-targets/{smbTargetId}/sync` — queues an `smb.sync` job for a given `{ imageId }` (or all images referenced by profiles using this target).
  - `POST /smb-targets/auto-create` — Windows-host-only endpoint (returns `501` / `422 unsupported_host` on Linux) that creates a local user, share directory, Windows SMB share, firewall rule, `share-credential` secret, and `SmbTarget` in one step. Input: `{ name, shareName, localPath?, hostAddress?, username, password, setInterfacePrivate?: bool }`.
- **Capabilities (`GET /system/capabilities`):**
  - Add `smb`: `{ canAutoCreate: bool, autoCreateReason?: string, defaultSharePath?: string, hostAddresses: [{ address, interfaceName, networkCategory? }] }` (`networkCategory` is `domain`, `private`, or `public` on Windows) so the UI knows whether to show the Windows one-click auto-create button vs the Linux guided Samba + CLI helper flow, and can warn + offer to switch a `public` NIC to `private`.
- **Unattend Template Rendering (`GET /agent/deployments/{id}/unattend` & preview):**
  - Accept optional query parameter `disk` (integer) on `GET /agent/deployments/{id}/unattend` so the agent passes the selected `target.Number` and `netdeployd` injects `.DiskIndex` into the rendered `windowsPE` pass.
  - Expose `.DiskIndex` (int, default `0` in previews) and `.EditionIndex` (int) to unattend template data.
  - Allow preview endpoint (`POST /unattend-templates/preview` / `{id}/preview`) to accept `installMethod: "agent" | "smb"` so admins can preview the rendered `windowsPE` pass.
- **`AgentDeploymentPlan`:**
  - In `smb` mode: `installMethod: "smb"`, `image` may omit `contentUrl` (or remain empty/optional — update `required` accordingly in OpenAPI so `smb` plans don't need an HTTP `install.wim` download URL), `unattendDestination: "setup-argument"`, and `smb: { uncPath, username, password, setupPath }`.

### 5.2 Database Schema (`internal/store/migrations/0017_smb_targets.sql`)

- `smb_targets` table: `id`, `name`, `unc_path`, `local_path` (nullable), `credential_secret_id` (nullable FK), `write_credential_secret_id` (nullable FK), `managed` (int/bool), `created_at`, `updated_at`, `etag`.
- `smb_target_images` table: `(smb_target_id, image_id)` primary key, `tree_id`, `status` (`pending`, `syncing`, `ready`, `failed`), `job_id` (nullable), `synced_at` (nullable), `error` (nullable).
- `profiles` table already has `install_method` and `smb_target_id` (verify existing migration; add FK/index if needed).

### 5.3 Content Staging & Sync (`internal/smbtarget`)

- **Shared SMB transport:** Extract or share the `go-smb2` connection/auth/path-parsing helper from `internal/backup/dest.go` (e.g. `internal/smbclient`) so both backups and SMB targets use the exact same battle-tested SMB2 client.
- **Target layout:** Each synced Windows image lives under `<share>/images/<imageId>/`:
  - All files from the image's CAS tree are written preserving relative paths (`setup.exe`, `sources/setup.exe`, `sources/install.wim`, etc.).
  - A `.netdeploy-manifest.json` file containing `{ "imageId": "...", "treeId": "...", "setupPath": "images/<imageId>/setup.exe" }` is written **last** once all files succeed.
  - On re-sync, if `.netdeploy-manifest.json` already matches `treeId`, sync is a fast no-op (marks `ready`). Otherwise, existing directory contents are replaced cleanly.
- **Sync job (`smb.sync`):**
  - Runs on the existing job runner (`LaneImport`), reporting byte-level progress (`0–100%`) and supporting cancellation.
  - Triggered automatically when a profile with `installMethod: smb` is saved/updated if the image isn't already `ready` on that target, or manually via `POST /smb-targets/{id}/sync`.
  - When a Windows image is deleted, best-effort remove `<share>/images/<imageId>/` and delete its `smb_target_images` rows.
- **Profile validation & arming:**
  - `installMethod: smb` requires `smbTargetId` pointing to an existing SMB target and a Windows `installImageId` whose tree contains `setup.exe` (or `sources/setup.exe`).
  - `validateProfile` reports an error/warning if the image is not yet `ready` on the target (`smb_image_not_synced` / `smb_image_syncing`).
  - Arming a deployment (or starting from the WinPE boot prompt) requires the image to be `ready` on the target.

### 5.4 Host Share Auto-Creation

#### Windows Host (`POST /api/v1/smb-targets/auto-create`)
- Available when running on Windows with administrative/service privileges (`Capabilities.smb.canAutoCreate == true`).
- Default share path: sibling directory outside `dataDir` (e.g. `C:\ProgramData\netdeploy-share` when `dataDir` is `C:\ProgramData\netdeploy`), never inside the private `dataDir`.
- Steps (idempotent where safe, rolling back on failure):
  1. Create directory if missing and configure NTFS ACLs: `SYSTEM` + `Administrators` = FullControl; target local user = ReadAndExecute (inherited).
  2. Create or update the local Windows user (default username `netdeploy-smb`, user-configurable) with the specified password, `PasswordNeverExpires`, `UserCannotChangePassword`, and non-interactive logon (not added to Administrators; minimal group membership).
  3. Create (or verify) the Windows SMB share (`New-SmbShare` / Win32 API) with read-only access granted to the local user (and `FullAccess` to `Administrators`/`SYSTEM` if needed), no guest/Everyone access.
  4. Enable Windows Firewall **"File and Printer Sharing (SMB-In)"** on the `Domain` and `Private` profiles only (never `Public`). If the selected `hostAddress` NIC currently has a `Public` network category and `setInterfacePrivate: true` was chosen by the user, switch that NIC's network category to `Private` (`Set-NetConnectionProfile -NetworkCategory Private`; `Domain` is assigned automatically by Windows when AD-joined). If left `Public`, return a warning in the response so the UI alerts the operator.
  5. Create the `share-credential` secret in `netdeployd` with `hint: <username>` and the password.
  6. Create the `SmbTarget` row with `uncPath: \\<hostAddress>\<shareName>`, `localPath: <sharePath>`, `credentialSecretId`, `managed: true`, and return it to the UI.
- Deleting a `managed` SMB target in the UI removes the `SmbTarget` record only (does not silently delete OS users or folders; the UI notes the share/user remain on the host if the admin wants to remove them).

#### Linux Host (`sudo netdeployd smb create` + UI Guided Helper)
- The daemon itself stays strictly unprivileged (ADR 0030).
- New offline CLI subcommand matching `cmd/netdeployd/admin.go`:
  ```
  sudo netdeployd smb create -data /var/lib/netdeploy -name "Local SMB" \
    -share netdeploy-images -path /srv/netdeploy-share -user netdeploy-smb -host 10.77.0.1
  ```
  (Prompts for password interactively or reads `-password-stdin` / generates a random password if `-generate-password` is passed.)
- What the CLI helper does:
  1. Checks it is running as root and that `smbd` and `smbpasswd` are installed (prints `sudo apt install samba` if missing).
  2. Acquires the data lock (`datalock.Acquire`, requiring `netdeploy` service to be stopped briefly, same as `admin reset-password`).
  3. Creates the share directory (e.g. `/srv/netdeploy-share`), owned by `netdeploy:<shareGroup>` with mode `2750` so `netdeployd` can write files and the Samba read-only account can read them.
  4. Creates a dedicated `nologin` local user (`netdeploy-smb`) in `<shareGroup>` and sets its Samba password via `smbpasswd -a -s`.
  5. Writes a Samba share config (e.g. `/etc/samba/netdeploy.conf` included from `/etc/samba/smb.conf` if not already included): `read only = yes`, `guest ok = no`, `valid users = <user>`, `force user = <user>`, `path = <sharePath>`, and reloads `smbd`.
  6. Writes a systemd drop-in `/etc/systemd/system/netdeploy.service.d/smb-share.conf` granting `ReadWritePaths=<sharePath>` and runs `systemctl daemon-reload` (if systemd is present).
  7. Opens the SQLite store + secrets key (preserving `netdeploy:netdeploy` ownership on any touched files), inserts the `share-credential` secret and the `SmbTarget` row (`managed: true`), and prints the resulting UNC path and confirmation to restart `netdeploy`.
- In the UI on Linux hosts:
  - The SMB Targets page lets the admin enter any existing share (local path or remote UNC) and includes a "Set up a Samba share on this host" panel showing both the copy-pasteable `sudo netdeployd smb create ...` command and a manual `smb.conf` snippet.

### 5.5 Unattend Templates (`internal/unattend`)

- Add `.DiskIndex` (int) and `.EditionIndex` (int) to `unattend.Data`.
- Update `builtinContent` to wrap a `<settings pass="windowsPE">` block inside `{{- if eq .InstallMethod "smb"}}...{{- end}}`:
  - `Microsoft-Windows-International-Core-WinPE`: sets `SetupUILanguage/UILanguage`, `InputLocale`, `SystemLocale`, `UILanguage`, `UserLocale` from `.OS`.
  - `Microsoft-Windows-Setup`:
    - `DiskConfiguration/Disk` (`DiskID="{{.DiskIndex}}"`, `WillWipeDisk=true`) — *(builder-check call)*: because Windows Setup's `unattend.xml` `<Extend>true</Extend>` can only be placed on the last partition, use Microsoft's documented UEFI GPT order: Partition 1 EFI 260 MB (`FAT32`), Partition 2 MSR 16 MB, Partition 3 Recovery 1024 MB (`NTFS`, `TypeID=de94bba4-06d1-4d40-a16a-bfd50179d6ac`), Partition 4 Primary Windows (`<Extend>true</Extend>`, `NTFS`). This keeps the agent out of disk partitioning in `smb` mode so custom `windowsPE` templates never conflict.
    - `ImageInstall/OSImage/InstallFrom/MetaData` (`/IMAGE/INDEX` = `{{.EditionIndex}}`) and `InstallTo` (`DiskID="{{.DiskIndex}}"`, `PartitionID="4"`).
    - `UserData`: `AcceptEula=true` (+ optional `ProductKey/Key` if `.OS.ProductKey` is set).
- `Render` continues to strip `windowsPE` when `d.InstallMethod != "smb"`, keeping all existing `agent` golden tests byte-for-byte identical.
- Add golden tests for `smb` mode in `internal/unattend/testdata/builtin/`.
- Custom templates keep their `windowsPE` pass untouched in `smb` mode (and if a custom template omits `windowsPE`, Windows Setup runs interactively for the PE phase and still applies `specialize`/`oobeSystem`).

### 5.6 WinPE Agent (`internal/agent/deploy`)

When `plan.InstallMethod == "smb"`:
1. **Select target disk:** Run existing `disk.Select` (using `plan.Disk.TargetDiskIndex` or auto-selection) so we know `target.Number` and can log it.
2. **Mount SMB share:** Run `net use * <uncPath> [/user:<username> <password>] /persistent:no` (never logging the password). Parse the assigned drive letter (e.g. `Z:`). Defer `net use <drive> /delete /y`.
3. **Fetch unattend:** If `plan.UnattendURL != ""`, download `plan.UnattendURL + "?disk=" + strconv.Itoa(target.Number)` to `<work>\unattend.xml`.
4. **Run `setup.exe`:**
   - Report stage `applying-image` (`0%`, `"Running Windows Setup from SMB share"`).
   - Launch `<drive>\<plan.SMB.SetupPath>` with `/noreboot` (and `/unattend:<work>\unattend.xml` when present).
   - Monitor context cancellation / server cancel polling while `setup.exe` runs (terminating the process tree if cancelled).
   - On non-zero exit code: search for `setuperr.log` (in `X:\$WINDOWS.~BT\Sources\Panther\`, `<winDrive>\$WINDOWS.~BT\Sources\Panther\`, and `<work>\`) and upload the tail to deployment logs before returning the error.
5. **Post-Setup steps (on exit code 0):**
   - Locate the newly installed Windows volume on `target` (checking mounted drive letters for `Windows\System32\ntoskrnl.exe`).
   - **OS drivers:** If `len(plan.OSDrivers) > 0`, report `injecting-drivers` and run the existing DISM `/Add-Driver /Recurse` logic against the installed Windows volume.
   - **2023 CA boot manager *(builder-check call)*:** If `plan.BootManager == "windows-uefi-ca-2023"`, temporarily assign a drive letter to the target disk's EFI System Partition, run `bcdboot <win>\Windows /s <esp>: /f UEFI /bootex`, and remove the temporary letter so 2023-CA-only Secure Boot machines can boot the installed OS (parity with `agent` mode). For `windows-pca-2011`, leave `setup.exe`'s boot files untouched.
   - **Unattend cleanup:** If `plan.Cleanup.RemoveUnattend`, install the existing `SetupComplete.cmd` cleanup step on the installed volume.
   - **Boot order:** Report `finalizing` and run the existing `internal/agent/firmware` logic to enforce `plan.BootOrderAfterDeploy` (`disk-first` or `network-first`) after `setup.exe` has written its UEFI boot entry.
   - Unmount the share, report `succeeded`, and reboot.

### 5.7 Web UI (`web/src`)

- **Settings → SMB Targets tab** (`web/src/pages/settings/SmbTargets.tsx`):
  - List configured SMB targets with their UNC path, write mode (`Local path` vs `Remote SMB`), managed badge, synced image statuses, Test button, Sync button, Edit, and Delete.
  - **Windows host:** prominent "Create share on this host" button opening a form (Share name, Folder path pre-filled from `Capabilities.smb.defaultSharePath`, Host IP selector from `Capabilities.smb.hostAddresses` showing each NIC's firewall network category—with a warning and optional "Switch this network adapter to Private" checkbox if the selected NIC is `Public`, Username default `netdeploy-smb`, Password with generate button) that calls `POST /smb-targets/auto-create` and immediately populates the target list.
  - **Linux host:** "Add existing share" form plus a collapsible "Create a Samba share on this host" helper showing the pre-filled `sudo netdeployd smb create ...` command and a manual `smb.conf` snippet.
- **Profiles (`web/src/pages/profiles/Profiles.tsx`):**
  - Enable `Install method` selector (`Agent (DISM over HTTP)` vs `SMB (setup.exe)`) for Windows profiles.
  - When `SMB` is selected, show the `SMB target` selector (with a shortcut to Settings → SMB Targets if none exist) and show image sync status / trigger sync.
- **Templates (`web/src/pages/templates/`):**
  - Add an `agent` / `smb` preview toggle so admins can inspect the rendered `windowsPE` pass, and document `.DiskIndex` and `.EditionIndex` in `Reference.tsx`.

---

## 6. What's Left to the Builder

- Exact Go package/file organization within `internal/smbtarget`, `internal/smbclient`, `cmd/netdeployd/smb_*.go`, and `internal/agent/deploy/smb.go`.
- Exact Windows API vs PowerShell (`New-SmbShare` / `New-LocalUser` / `icacls`) implementation for Windows auto-create (whichever is cleanest, testable, and works reliably on Windows 10/11 and Server 2019+).
- Exact `setup.exe` vs `sources\setup.exe` path choice from the synced ISO tree (verify in lab on Windows 11 24H2+ under WinPE to ensure the WDS deprecation dialog from ADR 0022 is not triggered).
- Unit tests (mocked SMB writer, unattend golden tests, agent `smb` runner tests, profile validation tests) and lab verification steps in `docs/dev/running-the-lab.md`.
