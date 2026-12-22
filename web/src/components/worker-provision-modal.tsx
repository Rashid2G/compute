import { useCallback, useEffect, useState } from 'react';
import { Check, Folder, Loader2, RefreshCw, Terminal, Wrench, X } from 'lucide-react';
import { toast } from 'sonner';

import { api, errorMessage } from '@/lib/api';
import type { OperationRecord, WorkerNodeRecord } from '@/lib/types';
import type { WorkerHostProbeResult } from '@/lib/types.generated';
import { cn } from '@/lib/utils';

interface WorkerProvisionModalProps {
  node: WorkerNodeRecord;
  onClose: () => void;
  onUpdated?: () => void;
  onOpenShell?: () => void;
}

const PROVISION_COMPONENTS = [
  { id: 'network_deps', label: 'Network Deps', desc: 'iproute2 & nftables bridge/NAT tooling' },
  { id: 'firecracker', label: 'Firecracker', desc: 'MicroVM hypervisor + jailer binaries' },
  { id: 'base_images', label: 'Base Images', desc: 'Kernel, rootfs & internal SSH key' },
  { id: 'podman', label: 'Podman', desc: 'OCI container runtime (no /dev/kvm needed)' },
  { id: 'qemu', label: 'QEMU', desc: 'Full VM hypervisor' },
] as const;

const STACK_PRESETS = [
  {
    id: 'microvm',
    label: 'Full MicroVM Stack',
    components: ['network_deps', 'firecracker', 'base_images'],
  },
  {
    id: 'podman',
    label: 'Podman Only',
    components: ['network_deps', 'podman'],
  },
  {
    id: 'all',
    label: 'All Runtimes',
    components: ['network_deps', 'firecracker', 'base_images', 'podman', 'qemu'],
  },
] as const;

const PROFILE_RUNTIMES = ['firecracker', 'qemu', 'podman'] as const;

function parseStringList(raw?: string): string[] {
  if (!raw) return [];
  try {
    const parsed: unknown = JSON.parse(raw);
    if (Array.isArray(parsed)) {
      return parsed.filter((x): x is string => typeof x === 'string');
    }
  } catch {
    // ignore
  }
  return [];
}

interface ParsedOpResult {
  logs?: string[];
  components?: Array<{ component: string; status: string; message?: string }>;
  component?: string;
  step?: string;
  status?: string;
}

function parseOpResult(raw?: string): ParsedOpResult | null {
  if (!raw) return null;
  try {
    const parsed: unknown = JSON.parse(raw);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as ParsedOpResult;
    }
  } catch {
    // ignore
  }
  return null;
}

export function WorkerProvisionModal({
  node,
  onClose,
  onUpdated,
  onOpenShell,
}: WorkerProvisionModalProps) {
  const [selectedComponents, setSelectedComponents] = useState<string[]>([
    'network_deps',
    'firecracker',
    'base_images',
  ]);
  const [desiredRuntimes, setDesiredRuntimes] = useState<string[]>(() =>
    parseStringList(node.desired_runtimes_json),
  );
  const [autoProvision, setAutoProvision] = useState<boolean>(
    Boolean(node.auto_provision),
  );
  const [probe, setProbe] = useState<WorkerHostProbeResult | null>(null);
  const [provisions, setProvisions] = useState<OperationRecord[]>([]);
  const [loadingOps, setLoadingOps] = useState(false);
  const [submittingProvision, setSubmittingProvision] = useState(false);
  const [savingProfile, setSavingProfile] = useState(false);
  const [probing, setProbing] = useState(false);

  const loadProvisions = useCallback(async () => {
    setLoadingOps(true);
    try {
      const list = await api.listWorkerProvisions(node.id);
      setProvisions(Array.isArray(list) ? list : []);
    } catch {
      // ignore transient errors
    } finally {
      setLoadingOps(false);
    }
  }, [node.id]);

  useEffect(() => {
    void loadProvisions();
    const timer = window.setInterval(() => {
      void loadProvisions();
    }, 2500);
    return () => window.clearInterval(timer);
  }, [loadProvisions]);

  function toggleComponent(id: string) {
    setSelectedComponents((prev) =>
      prev.includes(id) ? prev.filter((c) => c !== id) : [...prev, id],
    );
  }

  function toggleDesiredRuntime(rt: string) {
    setDesiredRuntimes((prev) =>
      prev.includes(rt) ? prev.filter((r) => r !== rt) : [...prev, rt],
    );
  }

  async function handleProbe() {
    setProbing(true);
    try {
      const res = await api.probeWorker(node.id);
      setProbe(res);
      toast.success(`Probed ${node.name}: ${res.doctor_summary || 'updated'}`);
      onUpdated?.();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setProbing(false);
    }
  }

  async function handleStartProvision() {
    if (selectedComponents.length === 0) {
      toast.error('Select at least one component to install');
      return;
    }
    setSubmittingProvision(true);
    try {
      const resp = await api.provisionWorker(node.id, {
        components: selectedComponents,
      });
      toast.success(
        `Provisioning queued (${resp.operation_id}) for ${resp.components.join(', ')}`,
      );
      await loadProvisions();
      onUpdated?.();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setSubmittingProvision(false);
    }
  }

  async function handleSaveProfile(convergeNow: boolean) {
    setSavingProfile(true);
    try {
      const res = await api.updateWorkerProfile(node.id, {
        desired_runtimes: desiredRuntimes,
        auto_provision: autoProvision,
        converge_now: convergeNow,
      });
      toast.success(
        res.converge?.status === 'provisioning'
          ? `Profile saved; converging (${res.converge.operation_id})`
          : 'Worker desired-state profile updated',
      );
      await loadProvisions();
      onUpdated?.();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setSavingProfile(false);
    }
  }

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4"
      role="dialog"
      aria-modal="true"
      aria-label={`Setup & Provision — ${node.name}`}
    >
      <div className="flex max-h-[88vh] w-full max-w-3xl flex-col border border-border bg-card shadow-lg">
        <div className="flex items-center justify-between border-b border-border px-4 py-3">
          <div className="flex items-center gap-2">
            <Wrench className="h-4 w-4 text-primary" />
            <div>
              <h3 className="text-[13px] font-semibold text-foreground">
                Host Dependencies & Profile — {node.name}
              </h3>
              <p className="font-mono text-[11px] text-muted-foreground">
                {node.id} · status: {node.status}
                {probe?.home_dir ? ` · home: ${probe.home_dir}` : ''}
              </p>
            </div>
          </div>
          <div className="flex items-center gap-2">
            {onOpenShell && node.status !== 'offline' && (
              <button
                type="button"
                onClick={() => {
                  onClose();
                  onOpenShell();
                }}
                className="inline-flex items-center gap-1 border border-border bg-background px-2.5 py-1 text-[11px] text-foreground hover:border-primary"
              >
                <Terminal className="h-3 w-3" />
                <span>Host Shell</span>
              </button>
            )}
            <button
              type="button"
              onClick={() => void handleProbe()}
              disabled={probing || node.status === 'offline'}
              className="inline-flex items-center gap-1 border border-border bg-background px-2.5 py-1 text-[11px] text-foreground hover:border-primary disabled:opacity-50"
            >
              {probing ? (
                <Loader2 className="h-3 w-3 animate-spin" />
              ) : (
                <RefreshCw className="h-3 w-3" />
              )}
              <span>Re-probe</span>
            </button>
            <button
              type="button"
              onClick={onClose}
              aria-label="Close setup modal"
              className="border border-border bg-background p-1 text-muted-foreground hover:text-foreground"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>

        <div className="flex-1 space-y-5 overflow-auto p-4">
          {probe && (
            <div className="border border-border bg-muted/20 px-3 py-2.5 font-mono text-[11px] space-y-1">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="inline-flex items-center gap-1.5 text-foreground">
                  <Folder className="h-3.5 w-3.5 text-primary" />
                  <span>Home: {probe.home_dir || '/opt/compute-worker'}</span>
                </span>
                <span className="text-muted-foreground">
                  {probe.os}/{probe.distro || 'linux'} · pkg: {probe.package_manager || 'none'} · policy: {probe.host_control_mode || 'full'}
                </span>
              </div>
              <div className="text-muted-foreground">
                {probe.doctor_summary}
                {probe.runtime_error ? ` · runtime deferred: ${probe.runtime_error}` : ''}
              </div>
            </div>
          )}

          <section className="space-y-2.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="text-[12px] font-medium text-foreground">
                Install Host Dependencies
              </div>
              <div className="flex flex-wrap items-center gap-1.5">
                {STACK_PRESETS.map((preset) => (
                  <button
                    key={preset.id}
                    type="button"
                    onClick={() => setSelectedComponents([...preset.components])}
                    className="border border-border bg-background px-2 py-0.5 text-[10.5px] text-muted-foreground hover:border-primary hover:text-foreground"
                  >
                    {preset.label}
                  </button>
                ))}
              </div>
            </div>
            <p className="text-[11px] text-muted-foreground">
              Idempotent installers run over the authenticated worker WebSocket, keep managed binaries inside the unified worker home, and automatically activate the microVM runtime when complete.
            </p>
            <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
              {PROVISION_COMPONENTS.map((comp) => {
                const active = selectedComponents.includes(comp.id);
                return (
                  <button
                    key={comp.id}
                    type="button"
                    onClick={() => toggleComponent(comp.id)}
                    className={cn(
                      'flex items-start justify-between border px-3 py-2 text-left transition-colors',
                      active
                        ? 'border-primary bg-primary/10 text-foreground'
                        : 'border-border bg-background text-muted-foreground hover:text-foreground',
                    )}
                  >
                    <div>
                      <div className="font-mono text-[12px] font-medium">
                        {comp.label}
                      </div>
                      <div className="text-[10.5px] text-muted-foreground">
                        {comp.desc}
                      </div>
                    </div>
                    {active && <Check className="mt-0.5 h-3.5 w-3.5 text-primary" />}
                  </button>
                );
              })}
            </div>
            <div className="flex justify-end pt-1">
              <button
                type="button"
                onClick={() => void handleStartProvision()}
                disabled={submittingProvision || selectedComponents.length === 0 || node.status === 'offline'}
                className="inline-flex h-8 items-center gap-1.5 bg-primary px-3 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover disabled:opacity-50"
              >
                {submittingProvision && (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                )}
                <span>Install Selected</span>
              </button>
            </div>
          </section>

          <section className="space-y-2 border-t border-border pt-4">
            <div className="text-[12px] font-medium text-foreground">
              Desired-State Profile
            </div>
            <div className="flex flex-wrap gap-2">
              {PROFILE_RUNTIMES.map((rt) => {
                const active = desiredRuntimes.includes(rt);
                return (
                  <button
                    key={rt}
                    type="button"
                    onClick={() => toggleDesiredRuntime(rt)}
                    className={cn(
                      'inline-flex items-center gap-1.5 border px-2.5 py-1 font-mono text-[11.5px]',
                      active
                        ? 'border-primary bg-primary/10 text-foreground font-medium'
                        : 'border-border bg-background text-muted-foreground hover:text-foreground',
                    )}
                  >
                    {active && <Check className="h-3 w-3 text-primary" />}
                    <span>{rt}</span>
                  </button>
                );
              })}
            </div>
            <label className="flex items-center gap-2 pt-1 text-[11.5px] text-foreground">
              <input
                type="checkbox"
                checked={autoProvision}
                onChange={(e) => setAutoProvision(e.target.checked)}
              />
              <span>Auto-provision missing desired runtimes whenever this worker connects</span>
            </label>
            <div className="flex justify-end gap-2 pt-1">
              <button
                type="button"
                disabled={savingProfile}
                onClick={() => void handleSaveProfile(false)}
                className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:border-primary disabled:opacity-50"
              >
                Save Profile
              </button>
              <button
                type="button"
                disabled={savingProfile}
                onClick={() => void handleSaveProfile(true)}
                className="inline-flex h-8 items-center gap-1.5 bg-primary px-3 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover disabled:opacity-50"
              >
                {savingProfile && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                <span>Save & Converge Now</span>
              </button>
            </div>
          </section>

          <section className="space-y-2 border-t border-border pt-4">
            <div className="flex items-center justify-between">
              <div className="text-[12px] font-medium text-foreground">
                Provisioning Pipeline & Live Logs
              </div>
              {loadingOps && (
                <Loader2 className="h-3 w-3 animate-spin text-muted-foreground" />
              )}
            </div>
            {provisions.length === 0 ? (
              <div className="border border-border bg-background px-3 py-3 text-[11px] text-muted-foreground">
                No provisioning operations recorded for this worker yet.
              </div>
            ) : (
              <div className="space-y-2">
                {provisions.slice(0, 6).map((op, idx) => {
                  const parsed = parseOpResult(op.result_json);
                  const logs = parsed?.logs ?? [];
                  const comps = parsed?.components ?? [];
                  return (
                    <div
                      key={op.id}
                      className="border border-border bg-background px-3 py-2 font-mono text-[11px] space-y-2"
                    >
                      <div className="flex items-center justify-between gap-2">
                        <span className="text-foreground">{op.id}</span>
                        <span
                          className={cn(
                            'border px-1.5 py-0.5 text-[10px] uppercase',
                            op.status === 'succeeded'
                              ? 'border-emerald-500/40 bg-emerald-500/10 text-emerald-400'
                              : op.status === 'failed'
                                ? 'border-destructive/40 bg-destructive/10 text-destructive'
                                : 'border-primary/40 bg-primary/10 text-primary',
                          )}
                        >
                          {op.status} ({op.progress}%)
                        </span>
                      </div>
                      {comps.length > 0 && (
                        <div className="flex flex-wrap gap-1.5">
                          {comps.map((c) => (
                            <span
                              key={c.component}
                              title={c.message || c.status}
                              className={cn(
                                'border px-1.5 py-0.5 text-[10px]',
                                c.status === 'failed'
                                  ? 'border-destructive/40 bg-destructive/10 text-destructive'
                                  : 'border-emerald-500/40 bg-emerald-500/10 text-emerald-400',
                              )}
                            >
                              {c.component}: {c.status}
                            </span>
                          ))}
                        </div>
                      )}
                      {op.error_msg && (
                        <div className="text-[10.5px] text-destructive">
                          {op.error_msg}
                        </div>
                      )}
                      {logs.length > 0 && idx < 2 && (
                        <pre className="max-h-40 overflow-auto bg-[#0b0e14] p-2 text-[10.5px] leading-relaxed text-[#e6edf3] whitespace-pre-wrap break-words">
                          {logs.slice(-30).join('\n')}
                        </pre>
                      )}
                    </div>
                  );
                })}
              </div>
            )}
          </section>
        </div>
      </div>
    </div>
  );
}
