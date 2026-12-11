# 37. SMB (`setup.exe`) Windows install route

Status: accepted (2026-12-10). Builds on [0007](0007-agent-and-smb-install-methods.md)
(no embedded SMB server), [0021](0021-secrets-storage.md) (`share-credential`
secrets), [0022](0022-building-boot-images.md), [0025](0025-agent.md),
[0026](0026-deployments.md), [0027](0027-unattend-templates.md),
[0030](0030-linux-hosts.md), and [0031](0031-packaging.md).

## Context
Windows deployments currently run exclusively via `installMethod: agent`, where
the WinPE agent partitions the disk, downloads `install.wim`/`install.esd` over
HTTP, applies it with DISM, writes `Windows\Panther\unattend.xml` (with the
`windowsPE` pass stripped), and installs boot files directly.

Some teams need native Windows Setup (`setup.exe`) compatibility for full
`autounattend.xml` workflows—including the `windowsPE` configuration pass
(custom disk layouts, PE-stage `RunSynchronous` commands, Setup UI/locale
settings, or interactive Setup when `windowsPE` is omitted)—while keeping
`netdeploy`'s profiles, secrets, live deployment tracking, OS driver groups, and
`bootOrderAfterDeploy` controls.

## Decision
- **No embedded SMB server (ADR 0007):** `netdeployd` continues to stage content
  onto an existing Windows or Samba share and never serves SMB itself.
- **Managed per-image sync (`localPath` or `go-smb2`):** Each `SmbTarget` writes
  either to a host-local filesystem path (`localPath`) or remotely to `uncPath`
  over SMB2 via `go-smb2` (sharing the transport helper with backups, ADR 0020).
  Windows ISO trees are synced once per image to `<share>/images/<imageId>/` via
  a queued `smb.sync` background job and verified with a trailing
  `.netdeploy-manifest.json` storing the CAS tree ID so deployments start
  without a multi-minute copy stall.
- **Windows host auto-create:** On elevated Windows hosts
  (`Capabilities.smb.canAutoCreate`), `POST /smb-targets/auto-create` creates a
  share directory outside `netdeployd`'s private data directory (ADR 0031), a
  dedicated local read-only account, the Windows SMB share, a `share-credential`
  secret, and a `managed: true` `SmbTarget`. It enables the Windows Firewall
  **File and Printer Sharing (SMB-In)** rule on `Domain` and `Private` profiles
  only (never `Public`), and optionally switches a `Public` deployment NIC to
  `Private` when explicitly requested by the operator (`setInterfacePrivate`).
- **Linux host offline CLI helper + guided UI:** The Linux daemon remains
  unprivileged (`User=netdeploy`, `NoNewPrivileges=yes`, `ProtectSystem=strict`,
  ADR 0030). Host Samba setup runs only via the offline root CLI helper
  `sudo netdeployd smb create ...`, which creates the share directory outside
  `/var/lib/netdeploy`, configures the dedicated Samba read-only account and
  share config, writes a systemd `ReadWritePaths=` drop-in, and records the
  `share-credential` secret and `SmbTarget` in the database. The web UI provides
  a guided Samba panel with the copy-pasteable command and manual `smb.conf`
  snippet.
- **Unattend `windowsPE` pass:** `unattend.Data` exposes `.DiskIndex` and
  `.EditionIndex`. In `smb` mode, `Render` preserves the `windowsPE` pass
  (leaving `agent` mode output byte-for-byte identical to
  `internal/unattend/testdata/builtin/`). The built-in template adds a
  `windowsPE` pass gated on `eq .InstallMethod "smb"` using Microsoft's
  documented UEFI GPT partition order so `<Extend>true</Extend>` sits on the
  final partition: Partition 1 EFI (260 MB FAT32) → Partition 2 MSR (16 MB) →
  Partition 3 Recovery (1024 MB NTFS) → Partition 4 Windows (`<Extend>true</Extend>`,
  `PartitionID="4"`). `GET /agent/unattend` accepts an optional `?disk=<n>`
  query parameter so the agent supplies the selected target disk index, and
  template preview endpoints accept an optional `installMethod`.
- **WinPE agent `setup.exe /noreboot` wrapper:** When `plan.InstallMethod == "smb"`,
  the agent selects the target disk, mounts `uncPath` via `net use` (never
  logging the plaintext password), fetches `unattend.xml?disk=<n>`, and runs
  `<drive>\<setupPath> /noreboot` (plus `/unattend:...` when present) while
  honouring cancellation. On failure it uploads the tail of `setuperr.log`. On
  success it locates the installed Windows volume, injects OS driver groups via
  DISM, runs `bcdboot <win>\Windows /s <esp>: /f UEFI /bootex` when
  `bootManager == "windows-uefi-ca-2023"` (parity with `agent` mode), installs
  unattend cleanup if enabled, enforces `bootOrderAfterDeploy` via UEFI
  firmware variables, unmounts the share, reports `succeeded`, and reboots.

## Consequences
- Windows images used with `installMethod: smb` consume ~5–6 GB on the target
  share per synced image, in exchange for zero staging delay at deployment time
  (including interactive WinPE boot-prompt deployments) and strict isolation of
  `netdeployd`'s private CAS directory.
- `agent` mode remains the default and is unchanged in behaviour and rendered
  unattend output.
- Deleting a `managed` `SmbTarget` removes the database record only; the host
  share folder and OS account are left intact for the administrator to remove
  explicitly.
- Plaintext SMB passwords are never written to server, agent, or deployment
  logs; client share credentials are decrypted only when building the running
  deployment's `AgentDeploymentPlan`.
