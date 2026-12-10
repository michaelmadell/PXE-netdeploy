import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ListChecks, Pencil, Plus, RefreshCw, Star, Trash2 } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router";
import { api, type Schemas } from "@/api/client";
import { Button } from "@/components/ui/button";
import { Checkbox, Field, FieldErrors, Input, RadioCards, Select } from "@/components/ui/form";
import { Alert, Badge, Dialog, PageHeader, td, th } from "@/components/ui/misc";
import { ApiError, errorMessage, unwrap } from "@/lib/problem";
import { linuxImages, useBootImages, useDriverGroups, useSettings, windowsImages } from "@/pages/boot/data";
import { useImages } from "@/pages/images/data";
import { Findings, useValidation } from "@/pages/deployments/parts";
import { useSmbTargets } from "@/pages/settings/SmbTargets";
import { BUILTIN, modeText, profileTemplateId, useTemplates } from "@/pages/templates/data";
import { LinuxInstallFields, linuxDraft, linuxInput, linuxProblems, type LinuxDraft } from "./LinuxInstallFields";
import { IdentityFields, OsFields, VariablesField, identityProblems, osToInput, parseVariables, type Identity, type OsDraft } from "./IdentityFields";

type Profile = Schemas["Profile"];
type ProfileInput = Schemas["ProfileInput"];

const identityText: Record<Schemas["IdentityMode"], string> = {
  none: "Set up by the person at the machine",
  local: "Local accounts",
  ad: "Active Directory join",
  entra: "Microsoft Entra",
};

const codes: Record<string, string> = {
  unknown_boot_image: "That boot image no longer exists.",
  install_image_unavailable: "That image is missing, not ready, or can’t be deployed by this kind of profile.",
  kind_changed: "A profile can’t switch between Windows and Linux. Make a new profile instead.",
  not_for_kind: "Some settings don’t apply to this kind of profile.",
  invalid_kernel_args: "Kernel arguments must fit on one line, without double quotes.",
  linux_account_required: "An automatic install needs an account with a password or an SSH key.",
  reserved_account_name: "That username belongs to a system account. Choose another.",
  invalid_ssh_key: "One of the SSH keys isn’t a key.",
  invalid_hostname_pattern: "The hostname pattern doesn’t parse.",
  template_format_mismatch: "That template is for the other kind of profile.",
  architecture_mismatch: "The boot image and the Windows image are for different architectures.",
  unknown_edition: "The Windows image has no such edition.",
  unknown_driver_group: "One of the driver groups no longer exists.",
  profile_in_use: "This profile is the default, or a client is assigned to it. Change those first.",
  unknown_unattend_template: "That unattend template no longer exists.",
  template_identity_mismatch: "The unattend template doesn’t handle these accounts. Choose another template, or change what it handles.",
  unknown_smb_target: "That SMB target no longer exists.",
  smb_target_required: "Choose an SMB target for SMB installs.",
  smb_setup_missing: "That Windows image has no setup.exe, so it can’t be installed over SMB.",
};
const message = (e: unknown) => (e instanceof ApiError && codes[e.code]) || errorMessage(e);

/** Reads settings fresh and sets the profile offered to machines that have none of their own. */
async function setDefaultProfile(id: string | null) {
  const cur = unwrap(await api.GET("/settings"));
  return unwrap(
    await api.PUT("/settings", {
      params: { header: { "If-Match": cur.etag ?? "*" } },
      body: { ...cur, bootPrompt: { ...cur.bootPrompt!, defaultProfileId: id } },
    }),
  );
}

export function ProfilesPage() {
  const qc = useQueryClient();
  const profiles = useQuery({
    queryKey: ["profiles"],
    queryFn: async () => unwrap(await api.GET("/profiles", { params: { query: { limit: 200 } } })),
  });
  const settings = useSettings();
  const bootImages = useBootImages();
  const images = useImages();
  const templates = useTemplates();
  const [editing, setEditing] = useState<Profile | "new" | null>(null);
  const [deleting, setDeleting] = useState<Profile | null>(null);
  const [checking, setChecking] = useState<Profile | null>(null);

  const refresh = () => {
    for (const key of ["profiles", "settings", "health"]) void qc.invalidateQueries({ queryKey: [key] });
  };
  const makeDefault = useMutation({ mutationFn: setDefaultProfile, onSuccess: refresh });
  const del = useMutation({
    mutationFn: async (id: string) => unwrap(await api.DELETE("/profiles/{profileId}", { params: { path: { profileId: id } } })),
    onSuccess: () => {
      refresh();
      setDeleting(null);
    },
  });

  const items = profiles.data?.items ?? [];
  const defaultId = settings.data?.bootPrompt?.defaultProfileId ?? null;
  const bootImage = (id: string) => bootImages.data?.items.find((b) => b.id === id);
  const edition = (p: Profile) => {
    const im = images.data?.items.find((i) => i.id === p.installImageId);
    const ed = im?.details?.kind === "windows" ? im.details.editions.find((e) => e.index === p.editionIndex) : undefined;
    return { image: im?.name ?? "Deleted image", edition: ed?.name ?? `Edition ${p.editionIndex}` };
  };
  const actions = (p: Profile) => (
    <div className="flex justify-end gap-1">
      {p.id !== defaultId && (
        <Button size="sm" variant="ghost" disabled={makeDefault.isPending} aria-label={`Make ${p.name} the default`} onClick={() => makeDefault.mutate(p.id)}>
          <Star aria-hidden /> Make default
        </Button>
      )}
      <Button size="sm" variant="ghost" aria-label={`Check ${p.name}`} onClick={() => setChecking(p)}>
        <ListChecks aria-hidden /> Check
      </Button>
      <Button size="sm" variant="ghost" aria-label={`Edit ${p.name}`} onClick={() => setEditing(p)}>
        <Pencil aria-hidden /> Edit
      </Button>
      <Button size="sm" variant="destructive-ghost" aria-label={`Delete ${p.name}`} onClick={() => { del.reset(); setDeleting(p); }}>
        <Trash2 aria-hidden /> Delete
      </Button>
    </div>
  );
  const newButton = (
    <Button variant="primary" onClick={() => setEditing("new")}>
      <Plus aria-hidden /> New profile
    </Button>
  );

  return (
    <div className="max-w-5xl">
      <PageHeader
        title="Profiles"
        description="A profile is what a machine can be turned into: for Windows, the boot image it starts and the edition it installs; for Linux, the installer image it boots over HTTP(S) Boot. The default profile is offered to any machine that network boots."
        actions={newButton}
      />

      {makeDefault.isError && (
        <Alert tone="error" className="mb-6" title="The default profile wasn’t changed">
          {message(makeDefault.error)}
        </Alert>
      )}
      {items.length > 0 && settings.data && !defaultId && (
        <Alert tone="warning" className="mb-6" title="No default profile">
          Machines that aren’t registered as clients get no answer when they network boot. Make one of these the default.
        </Alert>
      )}

      {profiles.isPending ? (
        <p className="text-muted-foreground">Loading profiles…</p>
      ) : profiles.isError ? (
        <Alert tone="error" title="Profiles couldn’t be loaded">
          {errorMessage(profiles.error)}
        </Alert>
      ) : items.length === 0 ? (
        <div className="rounded-lg border border-dashed px-6 py-12 text-center">
          <p className="font-medium">No profiles yet</p>
          <p className="mx-auto mt-1 max-w-prose text-sm text-muted-foreground">
            For Windows you need a built boot image and a Windows image; for Linux, an imported Linux installer ISO. Machines boot the profile.
          </p>
          <div className="mt-4 flex justify-center">{newButton}</div>
        </div>
      ) : (
        <div className="overflow-x-auto rounded-lg border bg-card px-5 py-2">
          <table className="w-full text-sm">
            <thead>
              <tr className="border-b">
                <th scope="col" className={th}>Name</th>
                <th scope="col" className={th}>Boot image</th>
                <th scope="col" className={th}>Installs</th>
                <th scope="col" className={th}>Accounts</th>
                <th scope="col" className={`${th} pr-0 text-right`}>Actions</th>
              </tr>
            </thead>
            <tbody>
              {items.map((p) => {
                if (p.kind === "linux") {
                  const im = images.data?.items.find((i) => i.id === p.installImageId);
                  const lx = im?.details?.kind === "linux" ? im.details : undefined;
                  return (
                    <tr key={p.id} className="border-b last:border-0">
                      <td className={td}>
                        <span className="font-medium">{p.name}</span> <Badge>Linux</Badge>{" "}
                        {p.id === defaultId && <Badge tone="success">Default</Badge>}
                        {p.description && <div className="text-xs text-muted-foreground">{p.description}</div>}
                      </td>
                      <td className={td}>
                        HTTP(S) Boot only
                        <div className="text-xs text-muted-foreground">PXE clients get no answer</div>
                      </td>
                      <td className={td}>
                        {im ? (
                          <Link to={`/images/${im.id}`} className="text-primary underline-offset-4 hover:underline">
                            {im.name}
                          </Link>
                        ) : (
                          "Deleted image"
                        )}
                        {lx && <div className="text-xs text-muted-foreground">{lx.description ?? lx.distribution ?? lx.family} · {lx.architecture}</div>}
                      </td>
                      <td className={td}>
                        {p.linux && p.linux.install !== "interactive" ? (
                          <>
                            {p.linux.account?.username ?? "–"}
                            <div className="text-xs text-muted-foreground">Automatic install</div>
                          </>
                        ) : (
                          "Set up in the installer"
                        )}
                      </td>
                      <td className={`${td} pr-0`}>{actions(p)}</td>
                    </tr>
                  );
                }
                const b = bootImage(p.bootImageId ?? "");
                const built = (b?.artifacts?.length ?? 0) > 0;
                const e = edition(p);
                return (
                  <tr key={p.id} className="border-b last:border-0">
                    <td className={td}>
                      <span className="font-medium">{p.name}</span>{" "}
                      {p.installMethod === "smb" && <Badge>SMB</Badge>}{" "}
                      {p.id === defaultId && <Badge tone="success">Default</Badge>}
                      {p.description && <div className="text-xs text-muted-foreground">{p.description}</div>}
                    </td>
                    <td className={td}>
                      {b ? (
                        <Link to={`/boot-images/${b.id}`} className="text-primary underline-offset-4 hover:underline">
                          {b.name}
                        </Link>
                      ) : (
                        "Deleted boot image"
                      )}
                      {b && !built && (
                        <div className="mt-1">
                          <Badge tone="warning">Not built: can’t boot yet</Badge>
                        </div>
                      )}
                    </td>
                    <td className={td}>
                      {e.edition}
                      <div className="text-xs text-muted-foreground">{e.image}</div>
                    </td>
                    <td className={td}>
                      {p.identity ? identityText[p.identity.mode] : "–"}
                      {p.unattendTemplateId && (
                        <div className="text-xs text-muted-foreground">
                          Template:{" "}
                          <Link to={`/templates/${p.unattendTemplateId}`} className="text-primary underline-offset-4 hover:underline">
                            {templates.data?.find((t) => t.id === p.unattendTemplateId)?.name ?? "…"}
                          </Link>
                        </div>
                      )}
                    </td>
                    <td className={`${td} pr-0`}>{actions(p)}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}

      <Dialog wide open={!!editing} onClose={() => setEditing(null)} title={editing === "new" ? "New profile" : "Edit profile"}>
        {editing && (
          <ProfileForm
            key={editing === "new" ? "new" : editing.etag}
            profile={editing === "new" ? null : editing}
            offerDefault={!defaultId}
            onDone={() => {
              refresh();
              setEditing(null);
            }}
            onCancel={() => setEditing(null)}
          />
        )}
      </Dialog>

      <Dialog
        open={!!checking}
        onClose={() => setChecking(null)}
        title={checking ? `Can “${checking.name}” be deployed?` : "Check profile"}
        footer={<Button onClick={() => setChecking(null)}>Close</Button>}
      >
        {checking && <ProfileCheck id={checking.id} />}
      </Dialog>

      <Dialog
        open={!!deleting}
        onClose={() => setDeleting(null)}
        title="Delete profile?"
        footer={
          <>
            <Button onClick={() => setDeleting(null)}>Keep</Button>
            <Button variant="destructive" disabled={del.isPending} onClick={() => deleting && del.mutate(deleting.id)}>
              {del.isPending ? "Deleting…" : "Delete profile"}
            </Button>
          </>
        }
      >
        <p className="text-sm">
          <span className="font-medium">{deleting?.name}</span> will be removed. Its boot image and Windows image are kept.
        </p>
        {del.isError && (
          <Alert tone="error" className="mt-4">
            {message(del.error)}
          </Alert>
        )}
      </Dialog>
    </div>
  );
}

function ProfileForm({
  profile,
  offerDefault,
  onDone,
  onCancel,
}: {
  profile: Profile | null;
  /** No default profile is set, so offer to make this one it. */
  offerDefault: boolean;
  onDone: () => void;
  onCancel: () => void;
}) {
  const qc = useQueryClient();
  const bootImages = useBootImages();
  const images = useImages();
  const templates = useTemplates();
  const driverGroups = useDriverGroups();
  const smbTargets = useSmbTargets();
  const sources = windowsImages(images.data?.items);
  const linuxSources = linuxImages(images.data?.items);
  const boots = bootImages.data?.items ?? [];
  const smbTargetItems = smbTargets.data?.items ?? [];

  const [kind, setKind] = useState<Schemas["ProfileKind"]>(profile?.kind ?? "windows");
  const [linuxImageId, setLinuxImageId] = useState(
    profile?.kind === "linux" ? profile.installImageId : linuxSources.filter((l) => l.linux.deployable).length === 1 ? linuxSources.find((l) => l.linux.deployable)!.image.id : "",
  );
  const [kernelArgs, setKernelArgs] = useState(profile?.kernelArgs ?? "");
  const [linux, setLinux] = useState<LinuxDraft>(() => linuxDraft(profile));
  const linuxIssues = linuxProblems(linux);

  const [name, setName] = useState(profile?.name ?? "");
  const [installMethod, setInstallMethod] = useState<Schemas["InstallMethod"]>(profile?.installMethod ?? "agent");
  const [smbTargetId, setSmbTargetId] = useState(profile?.smbTargetId ?? "");
  const [bootImageId, setBootImageId] = useState(profile?.bootImageId ?? (boots.length === 1 ? boots[0]!.id : ""));
  const [installImageId, setInstallImageId] = useState(
    profile?.kind === "windows" ? profile.installImageId : sources.length === 1 ? sources[0]!.image.id : "",
  );
  const [editionIndex, setEditionIndex] = useState<number | null>(profile?.editionIndex ?? null);
  const [bootOrder, setBootOrder] = useState(profile?.bootOrderAfterDeploy ?? "disk-first");
  const [asDefault, setAsDefault] = useState(offerDefault);
  const [identity, setIdentity] = useState<Identity>(profile?.identity ?? { mode: "none", skipEula: true });
  const [os, setOs] = useState<OsDraft>(profile?.osSettings ?? {});
  const [templateId, setTemplateId] = useState(profile ? profileTemplateId(profile) : BUILTIN);
  const [osGroups, setOsGroups] = useState<string[]>(profile?.osDriverGroupIds ?? []);
  const [varsText, setVarsText] = useState(
    Object.entries(profile?.variables ?? {})
      .map(([k, v]) => `${k}=${v}`)
      .join("\n"),
  );
  const problems = identity.mode === "entra" ? [] : identityProblems(identity);
  const vars = parseVariables(varsText);

  const boot = boots.find((b) => b.id === bootImageId);
  const source = sources.find((s) => s.image.id === installImageId);
  const mismatch = boot && source && boot.architecture !== source.win.architecture;
  const template = templates.data?.find((t) => t.id === templateId);
  const templateMismatch = !!template && identity.mode !== "entra" && !template.identityModes.includes(identity.mode);
  const missingVars = (template?.requiredVariables ?? []).filter((k) => !(vars.vars[k] ?? "").trim() && !(template?.variableDefaults?.[k] ?? "").trim());
  const linuxSource = linuxSources.find((l) => l.image.id === linuxImageId);
  const kernelArgsBad = kernelArgs.length > 1024 || /["\r\n]/.test(kernelArgs);
  const linuxValid = !!name.trim() && !!linuxSource?.linux.deployable && !kernelArgsBad && linuxIssues.length === 0;
  const selectedTarget = smbTargetItems.find((t) => t.id === smbTargetId);
  const syncedImage = selectedTarget && installImageId ? selectedTarget.syncedImages.find((im) => im.imageId === installImageId) : undefined;
  const syncImage = useMutation({
    mutationFn: async () =>
      unwrap(
        await api.POST("/smb-targets/{smbTargetId}/sync", {
          params: { path: { smbTargetId } },
          body: { imageId: installImageId },
        }),
      ),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["smb-targets"] });
      void qc.invalidateQueries({ queryKey: ["jobs"] });
    },
  });

  const windowsValid =
    !!name.trim() &&
    !!bootImageId &&
    !!installImageId &&
    editionIndex !== null &&
    (installMethod !== "smb" || !!smbTargetId) &&
    !mismatch &&
    !templateMismatch &&
    problems.length === 0 &&
    vars.bad.length === 0;
  const valid = kind === "linux" ? linuxValid : windowsValid;

  const save = useMutation({
    mutationFn: async () => {
      // Everything this form doesn't show (install method, driver groups, …) is kept as it was.
      const { id: _id, etag: _etag, createdAt: _c, updatedAt: _u, ...kept } = profile ?? ({} as Partial<Profile>);
      const input: ProfileInput =
        kind === "linux"
          ? {
              kind: "linux",
              name: name.trim(),
              description: kept.description,
              installImageId: linuxImageId,
              kernelArgs: kernelArgs.trim() || undefined,
              ...linuxInput(linux),
              variables: kept.variables,
            }
          : {
        kind: "windows",
        ...kept,
        installMethod,
        smbTargetId: installMethod === "smb" ? smbTargetId : null,
        name: name.trim(),
        bootImageId,
        installImageId,
        editionIndex: editionIndex!,
        bootOrderAfterDeploy: bootOrder,
        identity,
        osSettings: osToInput(os),
        variables: vars.vars,
        unattendTemplateId: templateId === BUILTIN ? null : templateId,
        osDriverGroupIds: osGroups,
            };
      const saved = profile
        ? unwrap(await api.PUT("/profiles/{profileId}", { params: { path: { profileId: profile.id }, header: { "If-Match": profile.etag } }, body: input }))
        : unwrap(await api.POST("/profiles", { body: input }));
      if (asDefault) await setDefaultProfile(saved.id);
      return saved;
    },
    onSuccess: onDone,
  });

  return (
    <FieldErrors value={save.error instanceof ApiError ? save.error.fields : []}>
      <form
        className="space-y-5"
        noValidate
        onSubmit={(e) => {
          e.preventDefault();
          if (valid) save.mutate();
        }}
      >
        <Field label="Name" path="name" hint="Shown in the menu on the machine, for example “Windows 11 Pro”.">
          {(p) => <Input {...p} maxLength={200} value={name} onChange={(e) => setName(e.target.value)} />}
        </Field>
        {!profile && (
          <RadioCards
            legend="Installs"
            value={kind}
            onChange={setKind}
            options={[
              { value: "windows", label: "Windows", description: "Boots a WinPE boot image; the netdeploy agent applies a Windows image." },
              { value: "linux", label: "Linux", description: "Boots the distribution’s own installer over HTTP(S) Boot, with Secure Boot." },
            ]}
          />
        )}
        {kind === "linux" ? (
          <>
            <LinuxFields sources={linuxSources} imageId={linuxImageId} onImage={setLinuxImageId} kernelArgs={kernelArgs} onKernelArgs={setKernelArgs} bad={kernelArgsBad} />
            <LinuxInstallFields value={linux} onChange={setLinux} />
            {linuxIssues.length > 0 && (
              <ul className="list-disc space-y-1 pl-5 text-sm text-muted-foreground">
                {linuxIssues.map((p) => (
                  <li key={p}>{p}</li>
                ))}
              </ul>
            )}
          </>
        ) : (
          <>
        <Field
          label="Boot image"
          path="bootImageId"
          hint={boots.length === 0 ? "No boot images yet. Make one on the Boot images page first." : boot && !(boot.artifacts?.length) ? "This boot image isn’t built yet, so machines can’t boot this profile until it is." : undefined}
        >
          {(p) => (
            <Select {...p} value={bootImageId} onChange={(e) => setBootImageId(e.target.value)}>
              <option value="" disabled>
                Choose a boot image…
              </option>
              {boots.map((b) => (
                <option key={b.id} value={b.id}>
                  {b.name} · {b.architecture}
                  {b.artifacts?.length ? "" : " · not built"}
                </option>
              ))}
            </Select>
          )}
        </Field>
        <div className="grid gap-5 sm:grid-cols-2">
          <Field label="Windows image" path="installImageId" hint={mismatch ? undefined : "What gets installed."}>
            {(p) => (
              <Select
                {...p}
                value={installImageId}
                onChange={(e) => {
                  setInstallImageId(e.target.value);
                  setEditionIndex(null);
                }}
              >
                <option value="" disabled>
                  Choose an image…
                </option>
                {sources.map(({ image, win }) => (
                  <option key={image.id} value={image.id}>
                    {image.name} · {win.architecture}
                  </option>
                ))}
              </Select>
            )}
          </Field>
          <Field label="Edition" path="editionIndex">
            {(p) => (
              <Select {...p} disabled={!source} value={editionIndex ?? ""} onChange={(e) => setEditionIndex(Number(e.target.value))}>
                <option value="" disabled>
                  Choose an edition…
                </option>
                {source?.win.editions.map((ed) => (
                  <option key={ed.index} value={ed.index}>
                    {ed.name}
                  </option>
                ))}
              </Select>
            )}
          </Field>
        </div>
        {mismatch && (
          <Alert tone="error">
            The boot image is {boot.architecture} and the Windows image is {source.win.architecture}. Choose a matching pair.
          </Alert>
        )}

        <RadioCards
          legend="Install method"
          value={installMethod}
          onChange={setInstallMethod}
          options={[
            {
              value: "agent",
              label: "Agent (DISM over HTTP)",
              description: "The WinPE agent partitions the disk and applies the Windows image over HTTP.",
            },
            {
              value: "smb",
              label: "SMB (setup.exe)",
              description: "WinPE mounts an SMB share and runs Windows Setup (setup.exe) with the full unattend file.",
            },
          ]}
        />

        {installMethod === "smb" && (
          <div className="space-y-3 rounded-md border bg-muted/30 p-4">
            <Field
              label="SMB target"
              path="smbTargetId"
              hint={
                smbTargetItems.length === 0 ? (
                  <>
                    No SMB targets configured yet.{" "}
                    <Link to="/settings?tab=smb" className="text-primary underline-offset-4 hover:underline">
                      Add one in Settings → SMB targets
                    </Link>
                    .
                  </>
                ) : (
                  <>
                    Share where the Windows image is staged for <code className="font-mono">setup.exe</code>.{" "}
                    <Link to="/settings?tab=smb" className="text-primary underline-offset-4 hover:underline">
                      Manage SMB targets
                    </Link>
                  </>
                )
              }
            >
              {(p) => (
                <Select {...p} value={smbTargetId} onChange={(e) => setSmbTargetId(e.target.value)}>
                  <option value="" disabled>
                    Choose an SMB target…
                  </option>
                  {smbTargetItems.map((t) => (
                    <option key={t.id} value={t.id}>
                      {t.name} · {t.uncPath}
                    </option>
                  ))}
                  {smbTargetId && !smbTargetItems.some((t) => t.id === smbTargetId) && (
                    <option value={smbTargetId}>{smbTargetId}</option>
                  )}
                </Select>
              )}
            </Field>

            {selectedTarget && installImageId && (
              <div className="flex flex-wrap items-center justify-between gap-2 text-sm">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-muted-foreground">Image status on target:</span>
                  {syncedImage?.status === "ready" ? (
                    <Badge tone="success">Ready</Badge>
                  ) : syncedImage?.status === "syncing" ? (
                    <Badge tone="warning">Syncing…</Badge>
                  ) : syncedImage?.status === "pending" ? (
                    <Badge tone="neutral">Pending</Badge>
                  ) : syncedImage?.status === "failed" ? (
                    <Badge tone="error">Failed</Badge>
                  ) : (
                    <Badge tone="neutral">Not synced</Badge>
                  )}
                  {syncedImage?.status === "failed" && syncedImage.error && (
                    <span className="text-xs text-destructive">{syncedImage.error}</span>
                  )}
                </div>
                {syncedImage?.status !== "ready" && syncedImage?.status !== "syncing" && (
                  <Button size="sm" variant="secondary" disabled={syncImage.isPending} onClick={() => syncImage.mutate()}>
                    <RefreshCw aria-hidden /> {syncImage.isPending ? "Queuing…" : "Sync image now"}
                  </Button>
                )}
              </div>
            )}
            {syncImage.isError && <Alert tone="error">{errorMessage(syncImage.error)}</Alert>}
            {selectedTarget && installImageId && syncedImage?.status !== "ready" && (
              <p className="text-xs text-muted-foreground">
                Saving an SMB profile also queues an image sync automatically if the image is not yet ready on the target.
              </p>
            )}
          </div>
        )}

        <RadioCards
          legend="After installing, the machine starts from"
          value={bootOrder}
          onChange={setBootOrder}
          options={[
            { value: "disk-first", label: "Its disk", description: "Normal for most machines. Network boot again from the firmware’s boot menu." },
            { value: "network-first", label: "The network", description: "Every start shows the boot prompt first, then continues to the disk." },
          ]}
        />

        <section className="space-y-3 border-t pt-5">
          <h3 className="text-sm font-semibold">Drivers installed into Windows</h3>
          {(driverGroups.data?.items.length ?? 0) === 0 ? (
            <p className="text-sm text-muted-foreground">
              No driver groups yet. Windows installs with its own drivers; add groups on the{" "}
              <Link to="/driver-groups" className="text-primary underline-offset-4 hover:underline">Driver groups</Link> page if it needs more.
            </p>
          ) : (
            <>
              <p className="text-sm text-muted-foreground">
                Added to the installed Windows after the image is applied. Storage drivers the boot image needed usually belong here too.
              </p>
              <div className="space-y-2.5">
                {driverGroups.data!.items.map((g) => (
                  <Checkbox
                    key={g.id}
                    label={g.name}
                    hint={g.description}
                    checked={osGroups.includes(g.id!)}
                    onChange={(on) => setOsGroups(on ? [...osGroups, g.id!] : osGroups.filter((x) => x !== g.id))}
                  />
                ))}
              </div>
            </>
          )}
        </section>

        <section className="space-y-4 border-t pt-5">
          <h3 className="text-sm font-semibold">Accounts and domain</h3>
          <IdentityFields value={identity} onChange={setIdentity} />
          {problems.length > 0 && (
            <ul className="list-disc space-y-1 pl-5 text-sm text-muted-foreground">
              {problems.map((p) => (
                <li key={p}>{p}</li>
              ))}
            </ul>
          )}
        </section>
        <section className="space-y-4 border-t pt-5">
          <h3 className="text-sm font-semibold">Windows settings</h3>
          <OsFields value={os} onChange={setOs} />
          <Field
            label="Unattend template"
            path="unattendTemplateId"
            hint={
              templateMismatch ? undefined : (
                <>
                  The answer file Setup reads. <Link to="/templates" className="text-primary underline-offset-4 hover:underline">Manage templates</Link>
                </>
              )
            }
          >
            {(p) => (
              <Select {...p} value={templateId} onChange={(e) => setTemplateId(e.target.value)}>
                {!templates.data && <option value={BUILTIN}>Built-in</option>}
                {(templates.data ?? []).map((t) => {
                  const handles = identity.mode === "entra" || t.identityModes.includes(identity.mode);
                  return (
                    <option key={t.id} value={t.id} disabled={!handles && t.id !== templateId}>
                      {t.name}
                      {handles ? "" : ` · doesn’t handle ${modeText[identity.mode].toLowerCase()}`}
                    </option>
                  );
                })}
              </Select>
            )}
          </Field>
          {templateMismatch && (
            <Alert tone="error">
              “{template.name}” handles {template.identityModes.map((m) => modeText[m].toLowerCase()).join(", ")}, not{" "}
              {modeText[identity.mode].toLowerCase()}. Choose another template.
            </Alert>
          )}
          <VariablesField
            text={varsText}
            onChange={setVarsText}
            hint={
              missingVars.length > 0
                ? `The template needs ${missingVars.join(", ")}: set ${missingVars.length === 1 ? "it" : "them"} here, or on each client. Arming refuses a machine without ${missingVars.length === 1 ? "it" : "them"}.`
                : "One name=value per line, for the computer name pattern and the unattend template ({{ .Variables.name }}). A client’s own variables override these."
            }
          />
        </section>

          </>
        )}

        {(offerDefault || asDefault) && (
          <Checkbox
            label="Make this the default profile"
            hint="Offered to every machine that network boots and has no profile of its own."
            checked={asDefault}
            onChange={setAsDefault}
          />
        )}

        {save.isError && <Alert tone="error">{message(save.error)}</Alert>}
        <div className="flex justify-end gap-2">
          <Button onClick={onCancel}>Cancel</Button>
          <Button type="submit" variant="primary" disabled={!valid || save.isPending}>
            {save.isPending ? "Saving…" : profile ? "Save" : "Create profile"}
          </Button>
        </div>
      </form>
    </FieldErrors>
  );
}

type LinuxSource = ReturnType<typeof linuxImages>[number];

/** A Linux profile's fields (ADR 0034): the installer image and extra kernel arguments. */
function LinuxFields({
  sources,
  imageId,
  onImage,
  kernelArgs,
  onKernelArgs,
  bad,
}: {
  sources: LinuxSource[];
  imageId: string;
  onImage: (id: string) => void;
  kernelArgs: string;
  onKernelArgs: (v: string) => void;
  bad: boolean;
}) {
  const source = sources.find((s) => s.image.id === imageId);
  const signers = source?.linux.boot.shim?.signers ?? [];
  return (
    <>
      <Field
        label="Linux image"
        path="installImageId"
        hint={sources.length === 0 ? "No Linux images yet. Import an installer ISO on the Images page first." : "Only Ubuntu images can be deployed for now."}
      >
        {(p) => (
          <Select {...p} value={imageId} onChange={(e) => onImage(e.target.value)}>
            <option value="" disabled>
              Choose an image…
            </option>
            {sources.map(({ image, linux }) => (
              <option key={image.id} value={image.id} disabled={!linux.deployable && image.id !== imageId}>
                {image.name} · {linux.architecture}
                {linux.deployable ? "" : " · can’t be deployed yet"}
              </option>
            ))}
          </Select>
        )}
      </Field>
      {source && !source.linux.deployable && (
        <Alert tone="error">{source.linux.deployableReason ?? "This image can’t be deployed yet."}</Alert>
      )}
      {source && !source.linux.boot.shim && (
        <Alert tone="error">This image has no shim, so it can’t boot under Secure Boot through netdeploy.</Alert>
      )}
      {source?.linux.boot.shim && !signers.includes("uefi-ca-2023") && (
        <Alert tone="warning">Its shim is signed by the Microsoft UEFI CA 2011 only: machines that trust only the 2023 CAs refuse it.</Alert>
      )}
      {source?.linux.boot.shim && signers.includes("uefi-ca-2023") && !signers.includes("uefi-ca-2011") && (
        <Alert tone="warning">Its shim is signed by the Microsoft UEFI CA 2023 only: machines without that CA refuse it.</Alert>
      )}
      <Field
        label="Extra kernel arguments"
        path="kernelArgs"
        hint={bad ? "One line, at most 1024 characters, without double quotes." : "Added after netdeploy’s own (ip=dhcp, the ISO’s URL). For example “autoinstall” or a serial console."}
      >
        {(p) => <Input {...p} maxLength={1024} value={kernelArgs} onChange={(e) => onKernelArgs(e.target.value)} />}
      </Field>
      <Alert tone="info" title="How machines start it">
        Machines boot Linux profiles over HTTP(S) Boot only; PXE machines get no answer. At the machine, an armed deployment starts
        after a countdown; otherwise a key opens the password prompt and a menu of Linux profiles, and with no key the machine boots
        from its disk.
      </Alert>
    </>
  );
}

/** POST /profiles/{id}/validate, as arming runs it. */
function ProfileCheck({ id }: { id: string }) {
  const v = useValidation(id);
  if (v.isPending) return <p className="text-sm text-muted-foreground">Checking…</p>;
  if (v.isError)
    return (
      <Alert tone="error" title="The profile couldn’t be checked">
        {errorMessage(v.error)}
      </Alert>
    );
  return (
    <div className="space-y-3">
      <p className="text-sm text-muted-foreground">
        {v.data.ok
          ? "Clients can be deployed with this profile."
          : "Arming a client with this profile is refused until the errors are fixed."}
      </p>
      <Findings findings={v.data.findings} />
    </div>
  );
}
