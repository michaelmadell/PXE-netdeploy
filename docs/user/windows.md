# Deploying Windows 11

The path: import an ISO, (optionally) add drivers, build a boot image, make a
profile, then deploy clients. The **Overview** page shows which step is
missing.

## 1. Import the Windows ISO (Images)

Upload a Windows 11 ISO. netdeploy reads its editions and the Microsoft-signed
boot managers it contains (2011 and 2023 CA). Uploads resume if interrupted.

## 2. Drivers (Driver packages, Driver groups), if needed

Upload vendor driver packs (zip, 7z or CAB). netdeploy reads their INF files
and checks their signatures (WHQL, vendor, unsigned). Put the packages you
need into **driver groups**:

- drivers WinPE needs to reach the network and the disk (NIC, storage such as
  Intel RST VMD or a RAID controller) go into the **boot image**;
- drivers the installed Windows needs go into the **profile** (OS drivers).

Many machines need neither: WinPE has inbox drivers for common hardware
(an Intel I210 NIC, for one).

## 3. Build a boot image (Boot images)

Create a boot image from the imported ISO: choose its driver groups and the
server addresses the agent should contact, then **Build**. netdeploy uses
wimlib (bundled on Windows, `wimtools` on Ubuntu) or DISM; a build takes
seconds to a minute. By default it uses the ISO's Setup image, which can add
OS drivers; plain WinPE (index 1) can't.

Rebuild when you change its drivers or after upgrading netdeploy: the boot
image page says when its inputs have changed since the last build.

## 4. Unattend template (Unattend templates), optional

Profiles use the **built-in** unattend template, which handles the computer
name, locale, product key and accounts. To add your own settings, copy it and
edit the copy; the preview shows the rendered file with every secret as
`********` and lets you switch between **Agent** and **SMB** install modes,
and saving checks it for each kind of accounts it handles.

In **Agent** mode, netdeploy strips `<settings pass="windowsPE">` before
writing the unattend file because the agent partitions the disk and applies the
image itself. In **SMB (`setup.exe`)** mode, `windowsPE` is preserved and
`.DiskIndex` and `.EditionIndex` are available to templates: the built-in
template includes a UEFI GPT `windowsPE` pass, and custom templates can define
their own `windowsPE` pass (or omit it to run Setup's PE stage interactively).

## 5. Make a profile (Profiles)

A Windows profile combines:

- the boot image and the Windows image and **edition** to install;
- the **install method**: **Agent (DISM over HTTP)** (the default) or
  **SMB (`setup.exe`)** with an SMB target;
- **accounts**: none (the user sets up Windows), local accounts (passwords
  from Secrets), or an **Active Directory** join, online with a join
  credential or offline with a per-client `djoin` blob;
- Windows settings: computer name pattern (for example
  `LAB-{{ .Client.Serial | last 6 }}`), locale, time zone, product key;
- OS driver groups, the unattend template, variables;
- the boot order after deploying: the installed disk first (the default) or
  the network first.

**Check** runs the same checks as deploying and lists anything that would
stop it. Make one profile the **default** for machines without their own.

## 6. Deploy (Clients)

Machines appear in **Clients** the first time they network boot, or add them
by MAC address. Give a client a profile, then **Deploy**: the next time it
network boots (PXE or HTTP(S) Boot) it shows a short countdown and installs.
Or, at the machine, press a key at the boot prompt, enter the password and
choose a profile.

The **Deployments** page shows each deployment's stage, progress and live
log. In **Agent** mode the agent partitions the disk, applies the image, adds
OS drivers, writes the boot files and sets the boot order; in **SMB** mode it
mounts the share, runs `setup.exe /noreboot`, then injects OS drivers, updates
the 2023 CA boot manager if configured, installs unattend cleanup and sets the
boot order (uploading the tail of `setuperr.log` if Setup fails). Windows Setup
then finishes on the machine (accounts, domain join). **Stop** cancels a
running deployment after the step in progress (or terminates `setup.exe` in
SMB mode).

## SMB (`setup.exe`) install method, optional

Use **SMB (`setup.exe`)** when you want Microsoft's native Windows Setup
instead of DISM over HTTP—for example, to run custom `windowsPE` unattend
passes (custom disk layouts, PE-stage `RunSynchronous` commands, Setup UI
settings) or interactive Setup.

### 1. Configure an SMB target (Settings → SMB Targets)

netdeploy writes imported Windows ISO trees to an existing Windows or Samba
share; it does not run an embedded SMB server.

- **Any existing share (local or remote NAS/file server):** click **Add SMB
  target**, enter the UNC path clients mount (e.g.
  `\\10.77.0.1\netdeploy-images`), choose a `share-credential` secret for
  read-only client access, and set either a **Local path** (fast local copy
  when the share is on the netdeploy host) or leave it blank to write remotely
  over SMB (with an optional separate write credential). Click **Test** to
  verify both server write access and client read access.
- **Windows host (one-click auto-create):** when netdeploy runs elevated on
  Windows, click **Create share on this host**. Choose the share name, folder
  path (outside netdeploy's private data directory), host IP address, username
  (default `netdeploy-smb`), and password. If the chosen adapter has a `Public`
  firewall profile, you can tick **Switch this network adapter to Private** so
  the SMB firewall rule (enabled on Domain and Private profiles only) allows
  clients through. netdeploy creates the local account, folder with read-only
  ACLs, Windows SMB share, firewall rule, encrypted `share-credential` secret,
  and SMB target in one step.
- **Linux host (`netdeployd smb create`):** `netdeployd` runs unprivileged on
  Linux, so share setup uses a root CLI helper (also shown pre-filled in
  **Settings → SMB Targets**). Install Samba (`sudo apt install samba`), stop
  the service briefly, run the helper, and start the service again:

  ```bash
  sudo systemctl stop netdeploy
  sudo netdeployd smb create -data /var/lib/netdeploy -name "Local SMB" \
    -share netdeploy-images -path /srv/netdeploy-share -user netdeploy-smb \
    -host 10.77.0.2 -generate-password
  sudo systemctl start netdeploy
  ```

  The helper creates the share directory, a dedicated `nologin` Samba account,
  `/etc/samba/netdeploy.conf`, a systemd `ReadWritePaths=` drop-in, the
  encrypted `share-credential` secret, and the SMB target. Use
  `-password-stdin` or omit `-generate-password` to supply your own password.

### 2. Sync the Windows image

Saving a profile with **Install method: SMB (`setup.exe`)** automatically
queues a background `smb.sync` job to copy the image's extracted ISO tree into
`<share>/images/<imageId>/` (verified by `.netdeploy-manifest.json`). You can
also trigger or retry a sync from **Settings → SMB Targets** or the profile
editor. Deployments require the image to be **Ready** on the chosen target.
