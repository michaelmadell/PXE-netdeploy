import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Check, Copy, FlaskConical, Pencil, Plus, RefreshCw, Server, Shuffle, Trash2 } from "lucide-react";
import { useState } from "react";
import { Link } from "react-router";
import { api, type Schemas } from "@/api/client";
import { JobProgress, useActiveJobs } from "@/components/JobProgress";
import { Button } from "@/components/ui/button";
import { Checkbox, Field, FieldErrors, Input, Select } from "@/components/ui/form";
import { Alert, Badge, Dialog, Section } from "@/components/ui/misc";
import { formatDateTime } from "@/lib/format";
import { ApiError, errorMessage, unwrap } from "@/lib/problem";
import { useSecrets } from "@/pages/clients/data";

export type SmbTarget = Schemas["SmbTarget"];
export type SmbTargetInput = Schemas["SmbTargetInput"];
export type SmbSyncedImage = Schemas["SmbSyncedImage"];
type SmbTestResult = Schemas["SmbTargetTestResult"];
type SmbCapabilities = Schemas["SmbCapabilities"];
type SmbHostAddress = Schemas["SmbHostAddress"];

const errorCodes: Record<string, string> = {
  smb_target_in_use: "One or more profiles still use this SMB target. Change or delete those profiles first.",
  smb_target_exists: "Another SMB target already has this name.",
  unsupported_host: "Automatic share creation is only available when netdeployd runs elevated on Windows.",
};
const smbError = (e: unknown) => (e instanceof ApiError && errorCodes[e.code]) || errorMessage(e);

/** Lists all SMB targets; polls while any image is pending or syncing. */
export function useSmbTargets() {
  return useQuery({
    queryKey: ["smb-targets"],
    queryFn: async () => unwrap(await api.GET("/smb-targets")),
    refetchInterval: (q) => {
      const items = q.state.data?.items ?? [];
      const busy = items.some((t) => t.syncedImages.some((im) => im.status === "pending" || im.status === "syncing"));
      return busy ? 4_000 : false;
    },
  });
}

function useCapabilities() {
  return useQuery({
    queryKey: ["capabilities"],
    queryFn: async () => unwrap(await api.GET("/system/capabilities")),
  });
}

const syncTone: Record<SmbSyncedImage["status"], "success" | "warning" | "neutral" | "error"> = {
  ready: "success",
  syncing: "warning",
  pending: "neutral",
  failed: "error",
};

const syncLabel: Record<SmbSyncedImage["status"], string> = {
  ready: "Ready",
  syncing: "Syncing",
  pending: "Pending",
  failed: "Failed",
};

const categoryLabel: Record<NonNullable<SmbHostAddress["networkCategory"]>, string> = {
  domain: "Domain",
  private: "Private",
  public: "Public",
};

/** Generates a 20-character random password using Web Crypto without logging it. */
function generatePassword(length = 20): string {
  const upper = "ABCDEFGHJKLMNPQRSTUVWXYZ";
  const lower = "abcdefghijkmnopqrstuvwxyz";
  const digits = "23456789";
  const symbols = "!@#$%^&*-_=+";
  const all = upper + lower + digits + symbols;
  const pick = (charset: string) => {
    const buf = new Uint32Array(1);
    crypto.getRandomValues(buf);
    return charset[buf[0]! % charset.length]!;
  };
  const chars = [pick(upper), pick(lower), pick(digits), pick(symbols)];
  while (chars.length < length) chars.push(pick(all));
  for (let i = chars.length - 1; i > 0; i--) {
    const buf = new Uint32Array(1);
    crypto.getRandomValues(buf);
    const j = buf[0]! % (i + 1);
    [chars[i], chars[j]] = [chars[j]!, chars[i]!];
  }
  return chars.join("");
}

export function SmbTargetsSection() {
  const qc = useQueryClient();
  const targets = useSmbTargets();
  const capabilities = useCapabilities();
  const syncJobs = useActiveJobs("smb.sync");

  const [editing, setEditing] = useState<SmbTarget | "new" | null>(null);
  const [autoCreating, setAutoCreating] = useState(false);
  const [deleting, setDeleting] = useState<SmbTarget | null>(null);
  const [testResults, setTestResults] = useState<Record<string, SmbTestResult>>({});
  const [testErrors, setTestErrors] = useState<Record<string, string>>({});
  const [syncNotices, setSyncNotices] = useState<Record<string, string>>({});
  const [autoCreateWarnings, setAutoCreateWarnings] = useState<string[]>([]);

  const smbCap = capabilities.data?.smb;
  const hostOs = capabilities.data?.hostOs;
  const canAutoCreate = smbCap?.canAutoCreate === true;

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["smb-targets"] });
    void qc.invalidateQueries({ queryKey: ["jobs"] });
  };

  const testTarget = useMutation({
    mutationFn: async (id: string) => {
      const res = unwrap(await api.POST("/smb-targets/{smbTargetId}/test", { params: { path: { smbTargetId: id } } }));
      return { id, res };
    },
    onMutate: (id) => {
      setTestErrors((prev) => {
        const next = { ...prev };
        delete next[id];
        return next;
      });
    },
    onSuccess: ({ id, res }) => {
      setTestResults((prev) => ({ ...prev, [id]: res }));
    },
    onError: (err, id) => {
      setTestResults((prev) => {
        const next = { ...prev };
        delete next[id];
        return next;
      });
      setTestErrors((prev) => ({ ...prev, [id]: smbError(err) }));
    },
  });

  const syncTarget = useMutation({
    mutationFn: async (id: string) => {
      const res = unwrap(await api.POST("/smb-targets/{smbTargetId}/sync", { params: { path: { smbTargetId: id } }, body: {} }));
      return { id, res };
    },
    onSuccess: ({ id, res }) => {
      refresh();
      const count = res.jobIds.length;
      setSyncNotices((prev) => ({
        ...prev,
        [id]: count > 0 ? `Queued ${count} image sync ${count === 1 ? "job" : "jobs"}.` : "No SMB profiles need syncing on this target.",
      }));
    },
    onError: (err, id) => {
      setSyncNotices((prev) => ({ ...prev, [id]: smbError(err) }));
    },
  });

  const del = useMutation({
    mutationFn: async (id: string) => unwrap(await api.DELETE("/smb-targets/{smbTargetId}", { params: { path: { smbTargetId: id } } })),
    onSuccess: () => {
      refresh();
      setDeleting(null);
    },
  });

  const items = targets.data?.items ?? [];
  const activeJobs = syncJobs.data?.items ?? [];

  const headerActions = (
    <div className="flex flex-wrap gap-2">
      {canAutoCreate && (
        <Button size="sm" variant="primary" onClick={() => setAutoCreating(true)}>
          <Server aria-hidden /> Create share on this host
        </Button>
      )}
      <Button size="sm" variant={canAutoCreate ? "secondary" : "primary"} onClick={() => setEditing("new")}>
        <Plus aria-hidden /> Add existing share
      </Button>
    </div>
  );

  return (
    <div className="space-y-6">
      <Section
        title="SMB targets"
        description="Windows or Samba shares where netdeploy stages Windows installation media for SMB (setup.exe) profiles."
        actions={headerActions}
      >
        {autoCreateWarnings.length > 0 && (
          <Alert tone="warning" className="mb-4" title="Share created with warnings">
            <ul className="list-disc space-y-1 pl-5">
              {autoCreateWarnings.map((w, i) => (
                <li key={i}>{w}</li>
              ))}
            </ul>
          </Alert>
        )}

        {activeJobs.length > 0 && (
          <div className="mb-4 space-y-3 rounded-md border bg-muted/40 p-3">
            {activeJobs.map((job) => (
              <JobProgress key={job.id} job={job} what="SMB sync" queuedText="Waiting to sync image" />
            ))}
          </div>
        )}

        {targets.isPending ? (
          <p className="text-sm text-muted-foreground">Loading SMB targets…</p>
        ) : targets.isError ? (
          <Alert tone="error" title="SMB targets couldn’t be loaded">
            {errorMessage(targets.error)}
          </Alert>
        ) : items.length === 0 ? (
          <div className="rounded-lg border border-dashed px-6 py-10 text-center">
            <p className="font-medium">No SMB targets yet</p>
            <p className="mx-auto mt-1 max-w-prose text-sm text-muted-foreground">
              {canAutoCreate
                ? "Create a managed share on this Windows host in one step, or connect an existing Windows or Samba share."
                : hostOs === "windows"
                  ? "Connect an existing Windows or Samba share, or run netdeployd elevated to create one on this host."
                  : "Connect an existing Windows or Samba share, or use the Samba helper below to create one on this host."}
            </p>
            <div className="mt-4 flex flex-wrap justify-center gap-2">{headerActions}</div>
          </div>
        ) : (
          <div className="space-y-4">
            {items.map((t) => {
              const testRes = testResults[t.id];
              const testErr = testErrors[t.id];
              const testingThis = testTarget.isPending && testTarget.variables === t.id;
              const syncingThis = syncTarget.isPending && syncTarget.variables === t.id;
              const syncNotice = syncNotices[t.id];
              return (
                <div key={t.id} className="rounded-md border p-4">
                  <div className="flex flex-wrap items-start justify-between gap-3">
                    <div className="min-w-0 space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span className="font-medium">{t.name}</span>
                        {t.managed && <Badge tone="success">Managed</Badge>}
                        <Badge tone="neutral">{t.localPath ? "Local path" : "Remote SMB"}</Badge>
                      </div>
                      <p className="font-mono text-xs text-muted-foreground">{t.uncPath}</p>
                      {t.localPath && (
                        <p className="text-xs text-muted-foreground">
                          Local path: <code className="font-mono">{t.localPath}</code>
                        </p>
                      )}
                    </div>
                    <div className="flex flex-wrap gap-1">
                      <Button size="sm" variant="ghost" disabled={testingThis} onClick={() => testTarget.mutate(t.id)}>
                        <FlaskConical aria-hidden /> {testingThis ? "Testing…" : "Test"}
                      </Button>
                      <Button size="sm" variant="ghost" disabled={syncingThis} onClick={() => syncTarget.mutate(t.id)}>
                        <RefreshCw aria-hidden /> {syncingThis ? "Syncing…" : "Sync"}
                      </Button>
                      <Button size="sm" variant="ghost" onClick={() => setEditing(t)}>
                        <Pencil aria-hidden /> Edit
                      </Button>
                      <Button
                        size="sm"
                        variant="destructive-ghost"
                        onClick={() => {
                          del.reset();
                          setDeleting(t);
                        }}
                      >
                        <Trash2 aria-hidden /> Delete
                      </Button>
                    </div>
                  </div>

                  <div className="mt-3 border-t pt-3">
                    <p className="text-xs font-medium text-muted-foreground">Synced images</p>
                    {t.syncedImages.length === 0 ? (
                      <p className="mt-1 text-xs text-muted-foreground">No images synced yet.</p>
                    ) : (
                      <ul className="mt-1.5 space-y-1.5 text-sm">
                        {t.syncedImages.map((im) => (
                          <li key={im.imageId} className="flex flex-wrap items-center gap-2">
                            <Badge tone={syncTone[im.status]}>{syncLabel[im.status]}</Badge>
                            <span>{im.imageName || im.imageId}</span>
                            {im.syncedAt && (
                              <span className="text-xs text-muted-foreground">· synced {formatDateTime(im.syncedAt)}</span>
                            )}
                            {im.status === "failed" && im.error && (
                              <span className="text-xs text-destructive">· {im.error}</span>
                            )}
                          </li>
                        ))}
                      </ul>
                    )}
                  </div>

                  {syncNotice && <p className="mt-3 text-xs text-muted-foreground">{syncNotice}</p>}

                  {testErr && (
                    <Alert tone="error" className="mt-3" title="Test failed">
                      {testErr}
                    </Alert>
                  )}
                  {testRes && (
                    <Alert tone={testRes.ok ? "success" : "error"} className="mt-3" title={testRes.ok ? "Share test passed" : "Share test failed"}>
                      <div className="space-y-1.5">
                        <div className="flex flex-wrap gap-2">
                          <Badge tone={testRes.writeOk ? "success" : "error"}>Server write: {testRes.writeOk ? "OK" : "Failed"}</Badge>
                          <Badge tone={testRes.clientReadOk ? "success" : "error"}>Client read: {testRes.clientReadOk ? "OK" : "Failed"}</Badge>
                        </div>
                        {testRes.message && <p>{testRes.message}</p>}
                        {testRes.warnings && testRes.warnings.length > 0 && (
                          <ul className="list-disc space-y-0.5 pl-5 text-xs">
                            {testRes.warnings.map((w, i) => (
                              <li key={i}>{w}</li>
                            ))}
                          </ul>
                        )}
                      </div>
                    </Alert>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </Section>

      {!capabilities.isPending && !canAutoCreate && hostOs === "windows" && smbCap?.autoCreateReason && (
        <Alert tone="info" title="Automatic share creation unavailable">
          {smbCap.autoCreateReason}
        </Alert>
      )}
      {!capabilities.isPending && !canAutoCreate && hostOs !== "windows" && <LinuxSambaHelper smbCap={smbCap} />}

      <Dialog
        wide
        open={!!editing}
        onClose={() => setEditing(null)}
        title={editing === "new" ? "Add SMB target" : "Edit SMB target"}
      >
        {editing && (
          <SmbTargetForm
            key={editing === "new" ? "new" : editing.etag}
            target={editing === "new" ? null : editing}
            onDone={() => {
              refresh();
              setEditing(null);
            }}
            onCancel={() => setEditing(null)}
          />
        )}
      </Dialog>

      <Dialog
        wide
        open={autoCreating}
        onClose={() => setAutoCreating(false)}
        title="Create share on this host"
      >
        {autoCreating && smbCap && (
          <WindowsAutoCreateForm
            smbCap={smbCap}
            onDone={(warnings) => {
              setAutoCreateWarnings(warnings);
              void qc.invalidateQueries({ queryKey: ["smb-targets"] });
              void qc.invalidateQueries({ queryKey: ["secrets", "share-credential"] });
              void qc.invalidateQueries({ queryKey: ["capabilities"] });
              setAutoCreating(false);
            }}
            onCancel={() => setAutoCreating(false)}
          />
        )}
      </Dialog>

      <Dialog
        open={!!deleting}
        onClose={() => setDeleting(null)}
        title="Delete SMB target?"
        footer={
          <>
            <Button onClick={() => setDeleting(null)}>Keep</Button>
            <Button variant="destructive" disabled={del.isPending} onClick={() => deleting && del.mutate(deleting.id)}>
              {del.isPending ? "Deleting…" : "Delete target"}
            </Button>
          </>
        }
      >
        <p className="text-sm">
          <span className="font-medium">{deleting?.name}</span> (<code className="font-mono text-xs">{deleting?.uncPath}</code>) will be removed from netdeploy.
        </p>
        {deleting?.managed && (
          <Alert tone="info" className="mt-3">
            Deleting a managed target removes the netdeploy record only. The OS share, local user, and folder on the host are left in place.
          </Alert>
        )}
        {del.isError && (
          <Alert tone="error" className="mt-4">
            {smbError(del.error)}
          </Alert>
        )}
      </Dialog>
    </div>
  );
}

function SmbTargetForm({
  target,
  onDone,
  onCancel,
}: {
  target: SmbTarget | null;
  onDone: () => void;
  onCancel: () => void;
}) {
  const shares = useSecrets("share-credential");
  const [name, setName] = useState(target?.name ?? "");
  const [uncPath, setUncPath] = useState(target?.uncPath ?? "");
  const [localPath, setLocalPath] = useState(target?.localPath ?? "");
  const [credentialSecretId, setCredentialSecretId] = useState(target?.credentialSecretId ?? "");
  const [writeCredentialSecretId, setWriteCredentialSecretId] = useState(target?.writeCredentialSecretId ?? "");

  const remoteMode = localPath.trim() === "";
  const valid = name.trim() !== "" && uncPath.trim() !== "";

  const save = useMutation({
    mutationFn: async () => {
      const body: SmbTargetInput = {
        name: name.trim(),
        uncPath: uncPath.trim(),
        localPath: localPath.trim() || null,
        credentialSecretId: credentialSecretId || null,
        writeCredentialSecretId: remoteMode ? writeCredentialSecretId || null : null,
      };
      if (target) {
        return unwrap(
          await api.PUT("/smb-targets/{smbTargetId}", {
            params: { path: { smbTargetId: target.id }, header: { "If-Match": target.etag } },
            body,
          }),
        );
      }
      return unwrap(await api.POST("/smb-targets", { body }));
    },
    onSuccess: onDone,
  });

  const secretHint =
    shares.data && shares.data.items.length === 0 ? (
      <>
        No share credentials yet.{" "}
        <Link className="text-primary underline-offset-4 hover:underline" to="/secrets">
          Add one on the Secrets page
        </Link>
        .
      </>
    ) : (
      <>
        A secret of kind share credential.{" "}
        <Link className="text-primary underline-offset-4 hover:underline" to="/secrets">
          Manage secrets
        </Link>
        .
      </>
    );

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
        <div className="grid gap-5 sm:grid-cols-2">
          <Field label="Name" path="name" hint="Display name shown when choosing an SMB target on profiles.">
            {(p) => <Input {...p} maxLength={200} value={name} onChange={(e) => setName(e.target.value)} placeholder="Local SMB" />}
          </Field>
          <Field label="UNC path" path="uncPath" hint="As seen by WinPE clients, for example \\10.77.0.1\netdeploy-images.">
            {(p) => (
              <Input
                {...p}
                className="font-mono"
                spellCheck={false}
                value={uncPath}
                onChange={(e) => setUncPath(e.target.value)}
                placeholder="\\10.77.0.1\netdeploy-images"
              />
            )}
          </Field>
        </div>

        <Field
          label="Local folder path (optional)"
          path="localPath"
          hint="Folder on this server that backs the share. Leave blank to write remotely to the UNC path over SMB."
        >
          {(p) => (
            <Input
              {...p}
              className="font-mono"
              spellCheck={false}
              value={localPath}
              onChange={(e) => setLocalPath(e.target.value)}
              placeholder="/srv/netdeploy-share or C:\ProgramData\netdeploy-share"
            />
          )}
        </Field>

        <div className="grid gap-5 sm:grid-cols-2">
          <Field label="Client read credential (optional)" path="credentialSecretId" hint={secretHint}>
            {(p) => (
              <Select {...p} value={credentialSecretId} onChange={(e) => setCredentialSecretId(e.target.value)}>
                <option value="">None (anonymous / guest)</option>
                {shares.data?.items.map((x) => (
                  <option key={x.id} value={x.id}>
                    {x.name}
                    {x.hint ? ` · ${x.hint}` : ""}
                  </option>
                ))}
                {credentialSecretId && !shares.data?.items.some((x) => x.id === credentialSecretId) && (
                  <option value={credentialSecretId}>{credentialSecretId}</option>
                )}
              </Select>
            )}
          </Field>

          {remoteMode && (
            <Field
              label="Server write credential (optional)"
              path="writeCredentialSecretId"
              hint="Used by netdeployd to sync images over SMB. Leave blank to reuse the client credential."
            >
              {(p) => (
                <Select {...p} value={writeCredentialSecretId} onChange={(e) => setWriteCredentialSecretId(e.target.value)}>
                  <option value="">Same as client credential</option>
                  {shares.data?.items.map((x) => (
                    <option key={x.id} value={x.id}>
                      {x.name}
                      {x.hint ? ` · ${x.hint}` : ""}
                    </option>
                  ))}
                  {writeCredentialSecretId && !shares.data?.items.some((x) => x.id === writeCredentialSecretId) && (
                    <option value={writeCredentialSecretId}>{writeCredentialSecretId}</option>
                  )}
                </Select>
              )}
            </Field>
          )}
        </div>

        {save.isError && <Alert tone="error">{smbError(save.error)}</Alert>}
        <div className="flex justify-end gap-2">
          <Button onClick={onCancel}>Cancel</Button>
          <Button type="submit" variant="primary" disabled={!valid || save.isPending}>
            {save.isPending ? "Saving…" : target ? "Save" : "Add target"}
          </Button>
        </div>
      </form>
    </FieldErrors>
  );
}

function WindowsAutoCreateForm({
  smbCap,
  onDone,
  onCancel,
}: {
  smbCap: SmbCapabilities;
  onDone: (warnings: string[]) => void;
  onCancel: () => void;
}) {
  const addresses = smbCap.hostAddresses ?? [];
  const defaultHost = addresses.find((a) => a.networkCategory !== "public")?.address ?? addresses[0]?.address ?? "";

  const [name, setName] = useState("Local SMB");
  const [shareName, setShareName] = useState("netdeploy-images");
  const [localPath, setLocalPath] = useState(smbCap.defaultSharePath ?? "");
  const [hostAddress, setHostAddress] = useState(defaultHost);
  const [setInterfacePrivate, setSetInterfacePrivate] = useState(false);
  const [username, setUsername] = useState("netdeploy-smb");
  const [password, setPassword] = useState(() => generatePassword());
  const [generated, setGenerated] = useState(true);

  const selectedNic = addresses.find((a) => a.address === hostAddress);
  const isPublic = selectedNic?.networkCategory === "public";
  const valid = name.trim() !== "" && shareName.trim() !== "" && username.trim() !== "" && password.length > 0;

  const create = useMutation({
    mutationFn: async () =>
      unwrap(
        await api.POST("/smb-targets/auto-create", {
          body: {
            name: name.trim(),
            shareName: shareName.trim(),
            localPath: localPath.trim() || null,
            hostAddress: hostAddress.trim() || null,
            username: username.trim(),
            password,
            setInterfacePrivate: isPublic ? setInterfacePrivate : false,
          },
        }),
      ),
    onSuccess: (res) => {
      setPassword("");
      onDone(res.warnings ?? []);
    },
  });

  return (
    <FieldErrors value={create.error instanceof ApiError ? create.error.fields : []}>
      <form
        className="space-y-5"
        noValidate
        onSubmit={(e) => {
          e.preventDefault();
          if (valid) create.mutate();
        }}
      >
        <p className="text-sm text-muted-foreground">
          Creates a local read-only Windows user, share folder with restricted NTFS permissions, SMB share, firewall rule (Domain &amp; Private
          profiles), encrypted share credential, and SMB target in one step.
        </p>

        <div className="grid gap-5 sm:grid-cols-2">
          <Field label="Target name" path="name">
            {(p) => <Input {...p} maxLength={200} value={name} onChange={(e) => setName(e.target.value)} />}
          </Field>
          <Field label="Share name" path="shareName" hint="Exposed as \\<host>\<shareName>.">
            {(p) => <Input {...p} className="font-mono" spellCheck={false} value={shareName} onChange={(e) => setShareName(e.target.value)} />}
          </Field>
        </div>

        <Field label="Local folder path" path="localPath" hint="Must be outside netdeploy’s private data folder.">
          {(p) => <Input {...p} className="font-mono" spellCheck={false} value={localPath} onChange={(e) => setLocalPath(e.target.value)} />}
        </Field>

        {addresses.length > 0 ? (
          <Field label="Host address" path="hostAddress" hint="Address WinPE clients use to connect to the share.">
            {(p) => (
              <Select
                {...p}
                value={hostAddress}
                onChange={(e) => {
                  setHostAddress(e.target.value);
                  setSetInterfacePrivate(false);
                }}
              >
                {addresses.map((a) => (
                  <option key={`${a.interfaceName}:${a.address}`} value={a.address}>
                    {a.address} · {a.interfaceName}
                    {a.networkCategory ? ` (${categoryLabel[a.networkCategory]})` : ""}
                  </option>
                ))}
              </Select>
            )}
          </Field>
        ) : (
          <Field label="Host address" path="hostAddress" hint="IPv4 address or hostname clients use to reach this server.">
            {(p) => <Input {...p} className="font-mono" spellCheck={false} value={hostAddress} onChange={(e) => setHostAddress(e.target.value)} />}
          </Field>
        )}

        {isPublic && (
          <div className="space-y-3">
            <Alert tone="warning" title="Selected adapter is on a Public network profile">
              Windows Firewall only opens SMB on Domain and Private networks. WinPE clients will not be able to reach this share while{" "}
              <span className="font-medium">{selectedNic.interfaceName}</span> is set to Public.
            </Alert>
            <Checkbox
              label="Switch this network adapter to Private"
              hint="Changes the Windows network profile for this adapter from Public to Private."
              checked={setInterfacePrivate}
              onChange={setSetInterfacePrivate}
            />
          </div>
        )}

        <div className="grid gap-5 sm:grid-cols-2">
          <Field label="Local read-only username" path="username" hint="Created (or updated) as a non-admin Windows account.">
            {(p) => <Input {...p} spellCheck={false} autoComplete="off" value={username} onChange={(e) => setUsername(e.target.value)} />}
          </Field>
          <Field
            label="Password"
            path="password"
            hint={
              generated
                ? "A strong random password has been generated and will be stored encrypted in netdeploy."
                : "Stored encrypted in netdeploy; never displayed again after creation."
            }
          >
            {(p) => (
              <div className="flex gap-2">
                <Input
                  {...p}
                  type="password"
                  autoComplete="new-password"
                  value={password}
                  onChange={(e) => {
                    setPassword(e.target.value);
                    setGenerated(false);
                  }}
                />
                <Button
                  size="md"
                  onClick={() => {
                    setPassword(generatePassword());
                    setGenerated(true);
                  }}
                >
                  <Shuffle aria-hidden /> Generate
                </Button>
              </div>
            )}
          </Field>
        </div>

        {create.isError && <Alert tone="error">{smbError(create.error)}</Alert>}
        <div className="flex justify-end gap-2">
          <Button
            onClick={() => {
              setPassword("");
              onCancel();
            }}
          >
            Cancel
          </Button>
          <Button type="submit" variant="primary" disabled={!valid || create.isPending}>
            {create.isPending ? "Creating share…" : "Create share"}
          </Button>
        </div>
      </form>
    </FieldErrors>
  );
}

function LinuxSambaHelper({ smbCap }: { smbCap: SmbCapabilities | undefined }) {
  const [copiedCmd, setCopiedCmd] = useState(false);
  const [copiedConf, setCopiedConf] = useState(false);

  const hostIp = smbCap?.hostAddresses?.[0]?.address ?? "<server-ip>";
  const cliCommand = `sudo netdeployd smb create -data /var/lib/netdeploy -name "Local SMB" -share netdeploy-images -path /srv/netdeploy-share -user netdeploy-smb -host ${hostIp}`;
  const smbConfSnippet = `[netdeploy-images]
  path = /srv/netdeploy-share
  read only = yes
  guest ok = no
  valid users = netdeploy-smb
  force user = netdeploy-smb`;

  const copyText = async (text: string, setCopied: (v: boolean) => void) => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      // Clipboard may be unavailable outside secure contexts.
    }
  };

  return (
    <details className="rounded-lg border bg-card px-5 py-4 text-sm">
      <summary className="cursor-pointer font-semibold">Create a Samba share on this host</summary>
      <div className="mt-4 space-y-4">
        <p className="text-muted-foreground">
          netdeployd stays unprivileged on Linux, so it does not modify Samba configuration at runtime.
          {smbCap?.autoCreateReason ? ` (${smbCap.autoCreateReason})` : ""} Run the helper command below with <code className="font-mono">sudo</code>{" "}
          while the <code className="font-mono">netdeploy</code> service is stopped to create the Samba share, systemd write access, secret, and SMB
          target in one step:
        </p>

        <div>
          <div className="mb-1.5 flex items-center justify-between gap-2">
            <span className="font-medium">Guided CLI helper</span>
            <Button size="sm" variant="ghost" onClick={() => void copyText(cliCommand, setCopiedCmd)}>
              {copiedCmd ? <Check aria-hidden /> : <Copy aria-hidden />} {copiedCmd ? "Copied" : "Copy"}
            </Button>
          </div>
          <pre className="overflow-x-auto rounded-md border bg-muted/50 p-3 font-mono text-xs">{cliCommand}</pre>
          <p className="mt-1.5 text-xs text-muted-foreground">
            Requires <code className="font-mono">samba</code> (<code className="font-mono">sudo apt install samba</code>). Prompts for a password or
            accepts <code className="font-mono">-generate-password</code>, then restart <code className="font-mono">netdeploy</code>.
          </p>
        </div>

        <div>
          <div className="mb-1.5 flex items-center justify-between gap-2">
            <span className="font-medium">Manual smb.conf snippet</span>
            <Button size="sm" variant="ghost" onClick={() => void copyText(smbConfSnippet, setCopiedConf)}>
              {copiedConf ? <Check aria-hidden /> : <Copy aria-hidden />} {copiedConf ? "Copied" : "Copy"}
            </Button>
          </div>
          <pre className="overflow-x-auto rounded-md border bg-muted/50 p-3 font-mono text-xs">{smbConfSnippet}</pre>
          <p className="mt-1.5 text-xs text-muted-foreground">
            If netdeployd runs under systemd with <code className="font-mono">ProtectSystem=strict</code>, grant write access to the share directory
            with a drop-in containing <code className="font-mono">ReadWritePaths=/srv/netdeploy-share</code>, then add the share above.
          </p>
        </div>
      </div>
    </details>
  );
}
