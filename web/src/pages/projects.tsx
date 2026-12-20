import { useMemo, useState } from 'react';
import {
  Check,
  Copy,
  Download,
  FileJson,
  FolderCode,
  RotateCw,
  Search,
  Server,
  Trash2,
} from 'lucide-react';
import { toast } from 'sonner';

import { CopyButton } from '@/components/copy-button';
import { StatusBadge } from '@/components/status-badge';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog';
import { api, errorMessage } from '@/lib/api';
import { formatRelativeTime } from '@/lib/format';
import type { ProjectEnvironmentRecord, VM } from '@/lib/types';
import { cn } from '@/lib/utils';

interface ProjectsPageProps {
  projectEnvs: ProjectEnvironmentRecord[];
  vms: VM[];
  onRefresh?: () => void;
}

type ExportRuntime = 'firecracker' | 'qemu' | 'podman';
type ExportNetworkMode = 'isolated' | 'account' | 'none';
type ExportLifecycle = 'warm' | 'ephemeral';

interface ExportConfigState {
  name: string;
  runtime: ExportRuntime;
  image: string;
  vcpus: number;
  memoryMb: number;
  diskGb: number;
  networkMode: ExportNetworkMode;
  apt: string;
  setup: string;
  secrets: string;
  outputs: string;
  lifecycle: ExportLifecycle;
  scriptBuild: string;
  scriptTest: string;
  scriptShell: string;
}

const DEFAULT_EXPORT_STATE: ExportConfigState = {
  name: 'my-project',
  runtime: 'firecracker',
  image: 'ubuntu-24.04',
  vcpus: 2,
  memoryMb: 2048,
  diskGb: 10,
  networkMode: 'isolated',
  apt: 'git, curl, build-essential',
  setup: 'npm ci',
  secrets: 'NPM_TOKEN',
  outputs: 'dist/',
  lifecycle: 'warm',
  scriptBuild: 'npm run build',
  scriptTest: 'npm test',
  scriptShell: 'bash',
};

function formatBytes(bytes?: number): string {
  if (!bytes || !Number.isFinite(bytes) || bytes <= 0) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let value = bytes;
  let unitIdx = 0;
  while (value >= 1024 && unitIdx < units.length - 1) {
    value /= 1024;
    unitIdx += 1;
  }
  const decimals = unitIdx === 0 || value >= 100 ? 0 : value >= 10 ? 1 : 2;
  return `${value.toFixed(decimals)} ${units[unitIdx]}`;
}

function shortHash(hash?: string): string {
  if (!hash) return '—';
  const trimmed = hash.trim();
  if (trimmed.length <= 12) return trimmed;
  return trimmed.slice(0, 12);
}

function getRuntimeMeta(runtime?: string): {
  label: string;
  title: string;
  className: string;
} {
  const kind = (runtime || 'firecracker').toLowerCase();
  if (kind === 'qemu') {
    return {
      label: 'QEMU',
      title: 'QEMU Full VM',
      className: 'border-violet-500/40 bg-violet-500/10 text-violet-400',
    };
  }
  if (kind === 'podman') {
    return {
      label: 'Podman',
      title: 'Podman Container',
      className: 'border-cyan-500/40 bg-cyan-500/10 text-cyan-400',
    };
  }
  return {
    label: 'FC',
    title: 'Firecracker MicroVM',
    className: 'border-border bg-muted/40 text-muted-foreground',
  };
}

function getEnvStatusClass(status?: string): string {
  const s = (status || '').toLowerCase();
  if (s === 'ready') {
    return 'border-emerald-500/30 bg-emerald-500/10 text-emerald-500';
  }
  if (s === 'building') {
    return 'border-amber-500/30 bg-amber-500/10 text-amber-500';
  }
  if (s === 'failed') {
    return 'border-destructive/30 bg-destructive/10 text-destructive';
  }
  return 'border-border bg-muted/40 text-muted-foreground';
}

function splitCommaOrLines(raw: string): string[] {
  return raw
    .split(/[,\n]/)
    .map((item) => item.trim())
    .filter(Boolean);
}

function splitLines(raw: string): string[] {
  return raw
    .split('\n')
    .map((item) => item.trim())
    .filter(Boolean);
}

function buildComputeJson(state: ExportConfigState): string {
  const apt = splitCommaOrLines(state.apt);
  const setup = splitLines(state.setup);
  const secrets = splitCommaOrLines(state.secrets);
  const outputs = splitCommaOrLines(state.outputs);

  const dependencies: Record<string, string[]> = {};
  if (apt.length > 0) dependencies.apt = apt;
  if (setup.length > 0) dependencies.setup = setup;
  if (secrets.length > 0) dependencies.secrets = secrets;

  const scripts: Record<string, string> = {};
  if (state.scriptBuild.trim()) scripts.build = state.scriptBuild.trim();
  if (state.scriptTest.trim()) scripts.test = state.scriptTest.trim();
  if (state.scriptShell.trim()) scripts.shell = state.scriptShell.trim();

  const spec: Record<string, unknown> = {
    name: state.name.trim() || 'my-project',
    runtime: state.runtime,
    image: state.image.trim() || 'ubuntu-24.04',
    vcpus: Math.max(1, Number(state.vcpus) || 2),
    memory_mb: Math.max(256, Number(state.memoryMb) || 2048),
    disk_gb: Math.max(1, Number(state.diskGb) || 10),
    network: {
      mode: state.networkMode,
    },
    ...(Object.keys(dependencies).length > 0 ? { dependencies } : {}),
    ...(outputs.length > 0 ? { workspace: { outputs } } : {}),
    lifecycle: state.lifecycle,
    ...(Object.keys(scripts).length > 0 ? { scripts } : {}),
  };

  return JSON.stringify(spec, null, 2);
}

async function copyText(value: string) {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(value);
    return;
  }
  const textarea = document.createElement('textarea');
  textarea.value = value;
  textarea.style.position = 'fixed';
  textarea.style.opacity = '0';
  document.body.appendChild(textarea);
  textarea.select();
  document.execCommand('copy');
  document.body.removeChild(textarea);
}

export function ProjectsPage({
  projectEnvs,
  vms,
  onRefresh,
}: ProjectsPageProps) {
  const [search, setSearch] = useState('');
  const [statusFilter, setStatusFilter] = useState<string>('all');

  const [exportOpen, setExportOpen] = useState(false);
  const [exportState, setExportState] =
    useState<ExportConfigState>(DEFAULT_EXPORT_STATE);
  const [copiedJson, setCopiedJson] = useState(false);

  const [pruneOpen, setPruneOpen] = useState(false);
  const [pruneMaxGb, setPruneMaxGb] = useState('');
  const [pruneTtlHours, setPruneTtlHours] = useState('');

  const [deleteTarget, setDeleteTarget] =
    useState<ProjectEnvironmentRecord | null>(null);

  const safeEnvs = useMemo(
    () => (Array.isArray(projectEnvs) ? projectEnvs : []),
    [projectEnvs],
  );

  const warmSandboxes = useMemo(
    () => vms.filter((vm) => Boolean(vm.project_key && vm.project_key.trim())),
    [vms],
  );

  const filteredEnvs = useMemo(() => {
    const q = search.trim().toLowerCase();
    return safeEnvs.filter((env) => {
      const matchesStatus =
        statusFilter === 'all' ||
        (env.status || '').toLowerCase() === statusFilter;
      if (!matchesStatus) return false;
      if (!q) return true;
      return (
        (env.project_name || '').toLowerCase().includes(q) ||
        (env.env_hash || '').toLowerCase().includes(q) ||
        (env.runtime || '').toLowerCase().includes(q) ||
        (env.arch || '').toLowerCase().includes(q) ||
        (env.id || '').toLowerCase().includes(q)
      );
    });
  }, [safeEnvs, search, statusFilter]);

  const totalCacheBytes = useMemo(
    () => safeEnvs.reduce((acc, env) => acc + (env.size_bytes || 0), 0),
    [safeEnvs],
  );
  const readyCount = useMemo(
    () => safeEnvs.filter((e) => (e.status || '').toLowerCase() === 'ready').length,
    [safeEnvs],
  );
  const buildingCount = useMemo(
    () =>
      safeEnvs.filter((e) => (e.status || '').toLowerCase() === 'building').length,
    [safeEnvs],
  );
  const failedCount = useMemo(
    () =>
      safeEnvs.filter((e) => (e.status || '').toLowerCase() === 'failed').length,
    [safeEnvs],
  );
  const runningWarmCount = useMemo(
    () =>
      warmSandboxes.filter((vm) => (vm.status || '').toLowerCase() === 'running')
        .length,
    [warmSandboxes],
  );

  const generatedJson = useMemo(
    () => buildComputeJson(exportState),
    [exportState],
  );

  function handleRebuild(env: ProjectEnvironmentRecord) {
    const label = env.project_name || shortHash(env.env_hash) || env.id;
    const toastID = toast.loading(`Rebuilding ${label}…`);
    void api
      .rebuildProjectEnv(env.id)
      .then(() => {
        toast.success(`Rebuild queued for ${label}`, { id: toastID });
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(`Could not rebuild ${label}`, {
          id: toastID,
          description: errorMessage(err),
        });
      });
  }

  function handleConfirmDelete() {
    if (!deleteTarget) return;
    const target = deleteTarget;
    const label = target.project_name || shortHash(target.env_hash) || target.id;
    setDeleteTarget(null);

    const toastID = toast.loading(`Deleting cached environment ${label}…`);
    void api
      .deleteProjectEnv(target.id)
      .then(() => {
        toast.success(`Deleted ${label}`, {
          id: toastID,
          description: 'Cached environment artifact removed.',
        });
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(`Could not delete ${label}`, {
          id: toastID,
          description: errorMessage(err),
        });
      });
  }

  function handlePruneSubmit(e: React.FormEvent) {
    e.preventDefault();
    const opts: { max_cache_gb?: number; ttl_hours?: number } = {};
    const parsedMax = Number(pruneMaxGb);
    if (pruneMaxGb.trim() !== '' && Number.isFinite(parsedMax) && parsedMax >= 0) {
      opts.max_cache_gb = parsedMax;
    }
    const parsedTtl = Number(pruneTtlHours);
    if (pruneTtlHours.trim() !== '' && Number.isFinite(parsedTtl) && parsedTtl >= 0) {
      opts.ttl_hours = parsedTtl;
    }

    setPruneOpen(false);
    setPruneMaxGb('');
    setPruneTtlHours('');

    const toastID = toast.loading('Pruning cached project environments…');
    void api
      .pruneProjectEnvs(opts)
      .then((res) => {
        toast.success(
          `Pruned ${res.pruned_count} environment${res.pruned_count === 1 ? '' : 's'}`,
          {
            id: toastID,
            description: `Freed ${formatBytes(res.freed_bytes)} of cache storage.`,
          },
        );
        onRefresh?.();
      })
      .catch((err) => {
        toast.error('Failed to prune cache', {
          id: toastID,
          description: errorMessage(err),
        });
      });
  }

  async function handleCopyJson() {
    try {
      await copyText(generatedJson);
      setCopiedJson(true);
      toast.success('Copied compute.json to clipboard');
      window.setTimeout(() => setCopiedJson(false), 1600);
    } catch {
      toast.error('Could not copy to clipboard');
    }
  }

  function handleDownloadJson() {
    try {
      const blob = new Blob([`${generatedJson}\n`], {
        type: 'application/json',
      });
      const url = URL.createObjectURL(blob);
      const anchor = document.createElement('a');
      anchor.href = url;
      anchor.download = 'compute.json';
      document.body.appendChild(anchor);
      anchor.click();
      document.body.removeChild(anchor);
      URL.revokeObjectURL(url);
      toast.success('Downloaded compute.json');
    } catch {
      toast.error('Could not download compute.json');
    }
  }

  return (
    <div className="space-y-5">
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="font-display text-[22px] font-medium tracking-tight text-foreground">
            Projects
          </h1>
          <p className="text-[12px] text-muted-foreground">
            Declarative{' '}
            <code className="font-mono text-[11px] text-foreground">
              compute.json
            </code>{' '}
            cached environments and warm sandboxes for the{' '}
            <code className="font-mono text-[11px] text-foreground">
              compute &lt;cmd&gt;
            </code>{' '}
            runner.
          </p>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setPruneOpen(true)}
            className="flex h-8 items-center gap-1.5 border border-border bg-background px-3 text-[12px] font-medium text-foreground hover:bg-muted/50 transition-colors"
          >
            <Trash2 className="h-3.5 w-3.5 text-muted-foreground" />
            <span>Prune Cache</span>
          </button>
          <button
            type="button"
            onClick={() => setExportOpen(true)}
            className="flex h-8 items-center gap-1.5 bg-primary px-3 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover transition-colors"
          >
            <FileJson className="h-3.5 w-3.5" />
            <span>Export compute.json</span>
          </button>
        </div>
      </div>

      {/* Summary Stat Row */}
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
        <div className="border border-border bg-background p-3.5 space-y-1">
          <div className="text-[11px] text-muted-foreground">
            Cached Environments
          </div>
          <div className="font-mono text-[18px] font-medium text-foreground tabular">
            {safeEnvs.length}
          </div>
          <div className="font-mono text-[11px] text-muted-foreground">
            {readyCount} ready
            {buildingCount > 0 ? ` · ${buildingCount} building` : ''}
            {failedCount > 0 ? ` · ${failedCount} failed` : ''}
          </div>
        </div>

        <div className="border border-border bg-background p-3.5 space-y-1">
          <div className="text-[11px] text-muted-foreground">
            Warm Project Sandboxes
          </div>
          <div className="font-mono text-[18px] font-medium text-foreground tabular">
            {warmSandboxes.length}
          </div>
          <div className="font-mono text-[11px] text-muted-foreground">
            {runningWarmCount} running · keyed by project_key
          </div>
        </div>

        <div className="border border-border bg-background p-3.5 space-y-1">
          <div className="text-[11px] text-muted-foreground">
            Total Cache Size
          </div>
          <div className="font-mono text-[18px] font-medium text-foreground tabular">
            {formatBytes(totalCacheBytes)}
          </div>
          <div className="font-mono text-[11px] text-muted-foreground">
            Deduplicated by env_hash
          </div>
        </div>
      </div>

      {/* Cached Project Environments Section */}
      <div className="space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="text-[13.5px] font-medium text-foreground">
              Cached Project Environments
            </h2>
            <p className="text-[11.5px] text-muted-foreground">
              Pre-built environment artifacts indexed by project name, runtime,
              architecture, and content hash.
            </p>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <div className="relative w-60">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
              <input
                type="text"
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                placeholder="Filter project, hash, arch…"
                aria-label="Filter cached project environments"
                className="h-8 w-full border border-border bg-background pl-8 pr-3 text-[12px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
              />
            </div>

            <div className="inline-flex border border-border bg-background h-8 text-[12px]">
              {(['all', 'ready', 'building', 'failed'] as const).map((st) => (
                <button
                  key={st}
                  type="button"
                  onClick={() => setStatusFilter(st)}
                  className={cn(
                    'px-2.5 capitalize transition-colors first:border-l-0 border-l border-border',
                    statusFilter === st
                      ? 'compute-selected font-medium'
                      : 'text-muted-foreground hover:text-foreground',
                  )}
                >
                  {st}
                </button>
              ))}
            </div>
          </div>
        </div>

        <div className="border border-border bg-background overflow-x-auto">
          <table className="w-full border-collapse text-left text-[12px]">
            <thead>
              <tr className="border-b border-border bg-muted/30 text-[11.5px] text-muted-foreground">
                <th className="py-2.5 px-3 font-normal">Project</th>
                <th className="py-2.5 px-3 font-normal">Runtime</th>
                <th className="py-2.5 px-3 font-normal">Arch</th>
                <th className="py-2.5 px-3 font-normal">Env Hash</th>
                <th className="py-2.5 px-3 font-normal">Size</th>
                <th className="py-2.5 px-3 font-normal">Status</th>
                <th className="py-2.5 px-3 font-normal">Last Used</th>
                <th className="py-2.5 px-3 text-right font-normal">Actions</th>
              </tr>
            </thead>

            {filteredEnvs.length === 0 ? (
              <tbody>
                <tr>
                  <td
                    colSpan={8}
                    className="py-14 text-center text-muted-foreground"
                  >
                    <FolderCode className="mx-auto h-7 w-7 text-muted-foreground/50 mb-2" />
                    <div className="text-[12.5px] text-foreground">
                      {safeEnvs.length === 0
                        ? 'No cached project environments yet.'
                        : 'No environments match the current filter.'}
                    </div>
                    <p className="text-[11.5px] text-muted-foreground/80 mt-1">
                      Export a{' '}
                      <code className="font-mono text-[11px]">compute.json</code>{' '}
                      into your repo and run{' '}
                      <code className="font-mono text-[11px]">
                        compute build
                      </code>{' '}
                      or{' '}
                      <code className="font-mono text-[11px]">compute test</code>{' '}
                      to populate the cache.
                    </p>
                  </td>
                </tr>
              </tbody>
            ) : (
              <tbody className="divide-y divide-border font-mono text-[11.5px]">
                {filteredEnvs.map((env) => {
                  const rt = getRuntimeMeta(env.runtime);
                  return (
                    <tr key={env.id} className="hover:bg-muted/30">
                      <td className="py-2.5 px-3">
                        <div className="font-sans font-medium text-foreground">
                          {env.project_name || 'unnamed-project'}
                        </div>
                        <div className="truncate max-w-[240px] text-[10.5px] text-muted-foreground">
                          {env.artifact_ref || env.id}
                        </div>
                      </td>
                      <td className="py-2.5 px-3">
                        <span
                          title={rt.title}
                          className={cn(
                            'inline-flex items-center border px-1.5 py-0.5 text-[10px] font-medium uppercase tracking-wide',
                            rt.className,
                          )}
                        >
                          {rt.label}
                        </span>
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {env.arch || 'amd64'}
                      </td>
                      <td className="py-2.5 px-3">
                        <div className="inline-flex items-center gap-1">
                          <span
                            title={env.env_hash}
                            className="text-foreground"
                          >
                            {shortHash(env.env_hash)}
                          </span>
                          {env.env_hash && (
                            <CopyButton
                              value={env.env_hash}
                              label="Copy env hash"
                              className="h-6 w-6"
                            />
                          )}
                        </div>
                      </td>
                      <td className="py-2.5 px-3 text-foreground tabular">
                        {formatBytes(env.size_bytes)}
                      </td>
                      <td className="py-2.5 px-3">
                        <span
                          className={cn(
                            'inline-flex items-center border px-2 py-0.5 text-[10.5px] uppercase',
                            getEnvStatusClass(env.status),
                          )}
                        >
                          {env.status || 'unknown'}
                        </span>
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {formatRelativeTime(env.last_used_at || env.created_at)}
                      </td>
                      <td className="py-2.5 px-3 text-right">
                        <div className="inline-flex items-center gap-1 font-sans">
                          <button
                            type="button"
                            onClick={() => handleRebuild(env)}
                            title="Rebuild cached environment"
                            className="inline-flex items-center gap-1 border border-border bg-background px-2 py-1 text-[11px] text-foreground hover:border-primary transition-colors"
                          >
                            <RotateCw className="h-3 w-3" />
                            <span>Rebuild</span>
                          </button>
                          <button
                            type="button"
                            onClick={() => setDeleteTarget(env)}
                            title="Delete cached environment"
                            aria-label={`Delete ${env.project_name || env.id}`}
                            className="inline-flex items-center border border-border bg-background px-2 py-1 text-[11px] text-muted-foreground hover:border-destructive/50 hover:text-destructive transition-colors"
                          >
                            <Trash2 className="h-3 w-3" />
                          </button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            )}
          </table>
        </div>
      </div>

      {/* Warm Project Sandboxes Section */}
      <div className="space-y-3">
        <div>
          <h2 className="text-[13.5px] font-medium text-foreground">
            Warm Project Sandboxes
          </h2>
          <p className="text-[11.5px] text-muted-foreground">
            Active or hibernated sandboxes bound to a project key for instant
            incremental command runs.
          </p>
        </div>

        <div className="border border-border bg-background overflow-x-auto">
          <table className="w-full border-collapse text-left text-[12px]">
            <thead>
              <tr className="border-b border-border bg-muted/30 text-[11.5px] text-muted-foreground">
                <th className="py-2.5 px-3 font-normal">Sandbox</th>
                <th className="py-2.5 px-3 font-normal">Project Key</th>
                <th className="py-2.5 px-3 font-normal">Runtime</th>
                <th className="py-2.5 px-3 font-normal">Status</th>
                <th className="py-2.5 px-3 font-normal">Env Hash</th>
              </tr>
            </thead>

            {warmSandboxes.length === 0 ? (
              <tbody>
                <tr>
                  <td
                    colSpan={5}
                    className="py-10 text-center text-muted-foreground"
                  >
                    <Server className="mx-auto h-6 w-6 text-muted-foreground/50 mb-2" />
                    <div className="text-[12px]">
                      No warm project sandboxes currently active.
                    </div>
                  </td>
                </tr>
              </tbody>
            ) : (
              <tbody className="divide-y divide-border font-mono text-[11.5px]">
                {warmSandboxes.map((vm) => {
                  const rt = getRuntimeMeta(vm.runtime);
                  return (
                    <tr key={vm.id} className="hover:bg-muted/30">
                      <td className="py-2.5 px-3">
                        <div className="font-sans font-medium text-foreground">
                          {vm.name || vm.id}
                        </div>
                        <div className="text-[10.5px] text-muted-foreground">
                          {vm.id}
                        </div>
                      </td>
                      <td className="py-2.5 px-3 text-foreground">
                        {vm.project_key}
                      </td>
                      <td className="py-2.5 px-3">
                        <span
                          title={rt.title}
                          className={cn(
                            'inline-flex items-center border px-1.5 py-0.5 text-[10px] font-medium uppercase tracking-wide',
                            rt.className,
                          )}
                        >
                          {rt.label}
                        </span>
                      </td>
                      <td className="py-2.5 px-3 font-sans">
                        <StatusBadge status={vm.status} />
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        <span title={vm.env_hash || undefined}>
                          {shortHash(vm.env_hash)}
                        </span>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            )}
          </table>
        </div>
      </div>

      {/* Confirm Delete Dialog */}
      <Dialog
        open={Boolean(deleteTarget)}
        onOpenChange={(open) => {
          if (!open) setDeleteTarget(null);
        }}
      >
        <DialogContent className="max-w-md rounded-none">
          <DialogHeader>
            <DialogTitle className="font-display text-[17px] font-medium">
              Delete Cached Environment
            </DialogTitle>
            <DialogDescription>
              Remove cached artifact for{' '}
              <span className="font-medium text-foreground">
                {deleteTarget?.project_name || deleteTarget?.id}
              </span>
              {deleteTarget?.env_hash ? (
                <>
                  {' '}
                  (
                  <code className="font-mono text-[11px]">
                    {shortHash(deleteTarget.env_hash)}
                  </code>
                  )
                </>
              ) : null}
              ? Future runs will rebuild this environment from{' '}
              <code className="font-mono text-[11px]">compute.json</code>.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <button
              type="button"
              onClick={() => setDeleteTarget(null)}
              className="h-8 border border-border bg-background px-3 text-[12px] text-muted-foreground hover:text-foreground"
            >
              Cancel
            </button>
            <button
              type="button"
              onClick={handleConfirmDelete}
              className="h-8 bg-destructive px-3 text-[12px] font-medium text-destructive-foreground hover:bg-destructive/90"
            >
              Delete Environment
            </button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Prune Cache Dialog */}
      <Dialog open={pruneOpen} onOpenChange={setPruneOpen}>
        <DialogContent className="max-w-md rounded-none">
          <form onSubmit={handlePruneSubmit} className="space-y-4">
            <DialogHeader>
              <DialogTitle className="font-display text-[17px] font-medium">
                Prune Environment Cache
              </DialogTitle>
              <DialogDescription>
                Evict least-recently-used cached project environments. Leave
                fields blank to use daemon defaults.
              </DialogDescription>
            </DialogHeader>

            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div>
                <label
                  htmlFor="prune-max-gb"
                  className="block text-[11px] text-muted-foreground mb-1"
                >
                  Max Cache Size (GB)
                </label>
                <input
                  id="prune-max-gb"
                  type="number"
                  min={0}
                  step="any"
                  value={pruneMaxGb}
                  onChange={(e) => setPruneMaxGb(e.target.value)}
                  placeholder="Optional (e.g. 20)"
                  className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                />
              </div>
              <div>
                <label
                  htmlFor="prune-ttl-hours"
                  className="block text-[11px] text-muted-foreground mb-1"
                >
                  TTL (Hours)
                </label>
                <input
                  id="prune-ttl-hours"
                  type="number"
                  min={0}
                  step="any"
                  value={pruneTtlHours}
                  onChange={(e) => setPruneTtlHours(e.target.value)}
                  placeholder="Optional (e.g. 168)"
                  className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                />
              </div>
            </div>

            <DialogFooter>
              <button
                type="button"
                onClick={() => setPruneOpen(false)}
                className="h-8 border border-border bg-background px-3 text-[12px] text-muted-foreground hover:text-foreground"
              >
                Cancel
              </button>
              <button
                type="submit"
                className="h-8 bg-primary px-3 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover"
              >
                Prune Cache
              </button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      {/* Export compute.json Dialog */}
      <Dialog open={exportOpen} onOpenChange={setExportOpen}>
        <DialogContent className="max-w-4xl rounded-none max-h-[90vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle className="font-display text-[17px] font-medium">
              Export compute.json
            </DialogTitle>
            <DialogDescription>
              Configure a declarative environment manifest for{' '}
              <code className="font-mono text-[11px]">compute &lt;cmd&gt;</code>
              . Secret values are never stored — specify environment variable
              names only.
            </DialogDescription>
          </DialogHeader>

          <div className="grid grid-cols-1 gap-5 lg:grid-cols-2">
            {/* Builder Form */}
            <div className="space-y-3">
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="cj-name"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    Project Name
                  </label>
                  <input
                    id="cj-name"
                    type="text"
                    value={exportState.name}
                    onChange={(e) =>
                      setExportState((s) => ({ ...s, name: e.target.value }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="cj-runtime"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    Runtime
                  </label>
                  <select
                    id="cj-runtime"
                    value={exportState.runtime}
                    onChange={(e) =>
                      setExportState((s) => ({
                        ...s,
                        runtime: e.target.value as ExportRuntime,
                      }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  >
                    <option value="firecracker">firecracker</option>
                    <option value="qemu">qemu</option>
                    <option value="podman">podman</option>
                  </select>
                </div>
              </div>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="cj-image"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    Base Image
                  </label>
                  <input
                    id="cj-image"
                    type="text"
                    value={exportState.image}
                    onChange={(e) =>
                      setExportState((s) => ({ ...s, image: e.target.value }))
                    }
                    placeholder="ubuntu-24.04"
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="cj-lifecycle"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    Lifecycle
                  </label>
                  <select
                    id="cj-lifecycle"
                    value={exportState.lifecycle}
                    onChange={(e) =>
                      setExportState((s) => ({
                        ...s,
                        lifecycle: e.target.value as ExportLifecycle,
                      }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  >
                    <option value="warm">warm</option>
                    <option value="ephemeral">ephemeral</option>
                  </select>
                </div>
              </div>

              <div className="grid grid-cols-3 gap-2.5">
                <div>
                  <label
                    htmlFor="cj-vcpus"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    vCPUs
                  </label>
                  <input
                    id="cj-vcpus"
                    type="number"
                    min={1}
                    max={64}
                    value={exportState.vcpus}
                    onChange={(e) =>
                      setExportState((s) => ({
                        ...s,
                        vcpus: Number(e.target.value) || 1,
                      }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="cj-memory"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    Memory (MB)
                  </label>
                  <input
                    id="cj-memory"
                    type="number"
                    min={256}
                    step={256}
                    value={exportState.memoryMb}
                    onChange={(e) =>
                      setExportState((s) => ({
                        ...s,
                        memoryMb: Number(e.target.value) || 2048,
                      }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="cj-disk"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    Disk (GB)
                  </label>
                  <input
                    id="cj-disk"
                    type="number"
                    min={1}
                    value={exportState.diskGb}
                    onChange={(e) =>
                      setExportState((s) => ({
                        ...s,
                        diskGb: Number(e.target.value) || 10,
                      }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
              </div>

              <div>
                <label
                  htmlFor="cj-network"
                  className="block text-[11px] text-muted-foreground mb-1"
                >
                  Network Mode
                </label>
                <select
                  id="cj-network"
                  value={exportState.networkMode}
                  onChange={(e) =>
                    setExportState((s) => ({
                      ...s,
                      networkMode: e.target.value as ExportNetworkMode,
                    }))
                  }
                  className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="isolated">isolated (default)</option>
                  <option value="account">account</option>
                  <option value="none">none</option>
                </select>
              </div>

              <div>
                <label
                  htmlFor="cj-apt"
                  className="block text-[11px] text-muted-foreground mb-1"
                >
                  dependencies.apt (comma-separated)
                </label>
                <input
                  id="cj-apt"
                  type="text"
                  value={exportState.apt}
                  onChange={(e) =>
                    setExportState((s) => ({ ...s, apt: e.target.value }))
                  }
                  placeholder="git, curl, build-essential"
                  className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                />
              </div>

              <div>
                <label
                  htmlFor="cj-setup"
                  className="block text-[11px] text-muted-foreground mb-1"
                >
                  dependencies.setup (one command per line)
                </label>
                <textarea
                  id="cj-setup"
                  rows={2}
                  value={exportState.setup}
                  onChange={(e) =>
                    setExportState((s) => ({ ...s, setup: e.target.value }))
                  }
                  placeholder="npm ci"
                  className="w-full border border-border bg-background px-2.5 py-1.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                />
              </div>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <div>
                  <label
                    htmlFor="cj-secrets"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    dependencies.secrets (names only)
                  </label>
                  <input
                    id="cj-secrets"
                    type="text"
                    value={exportState.secrets}
                    onChange={(e) =>
                      setExportState((s) => ({ ...s, secrets: e.target.value }))
                    }
                    placeholder="NPM_TOKEN, DATABASE_URL"
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="cj-outputs"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    workspace.outputs (comma-separated)
                  </label>
                  <input
                    id="cj-outputs"
                    type="text"
                    value={exportState.outputs}
                    onChange={(e) =>
                      setExportState((s) => ({ ...s, outputs: e.target.value }))
                    }
                    placeholder="dist/, coverage/"
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
              </div>

              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3 pt-1 border-t border-border">
                <div>
                  <label
                    htmlFor="cj-script-build"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    scripts.build
                  </label>
                  <input
                    id="cj-script-build"
                    type="text"
                    value={exportState.scriptBuild}
                    onChange={(e) =>
                      setExportState((s) => ({
                        ...s,
                        scriptBuild: e.target.value,
                      }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[11.5px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="cj-script-test"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    scripts.test
                  </label>
                  <input
                    id="cj-script-test"
                    type="text"
                    value={exportState.scriptTest}
                    onChange={(e) =>
                      setExportState((s) => ({
                        ...s,
                        scriptTest: e.target.value,
                      }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[11.5px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label
                    htmlFor="cj-script-shell"
                    className="block text-[11px] text-muted-foreground mb-1"
                  >
                    scripts.shell
                  </label>
                  <input
                    id="cj-script-shell"
                    type="text"
                    value={exportState.scriptShell}
                    onChange={(e) =>
                      setExportState((s) => ({
                        ...s,
                        scriptShell: e.target.value,
                      }))
                    }
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[11.5px] text-foreground focus:border-primary focus:outline-none"
                  />
                </div>
              </div>
            </div>

            {/* Live JSON Preview */}
            <div className="flex flex-col border border-border bg-muted/20 min-h-[340px]">
              <div className="flex items-center justify-between border-b border-border bg-muted/30 px-3 py-2">
                <span className="font-mono text-[11px] text-muted-foreground">
                  compute.json
                </span>
                <div className="flex items-center gap-1.5">
                  <button
                    type="button"
                    onClick={() => void handleCopyJson()}
                    className="inline-flex h-7 items-center gap-1 border border-border bg-background px-2.5 text-[11px] font-medium text-foreground hover:border-primary transition-colors"
                  >
                    {copiedJson ? (
                      <>
                        <Check className="h-3 w-3 text-emerald-500" />
                        <span>Copied</span>
                      </>
                    ) : (
                      <>
                        <Copy className="h-3 w-3" />
                        <span>Copy JSON</span>
                      </>
                    )}
                  </button>
                  <button
                    type="button"
                    onClick={handleDownloadJson}
                    className="inline-flex h-7 items-center gap-1 bg-primary px-2.5 text-[11px] font-medium text-primary-foreground hover:bg-primary-hover transition-colors"
                  >
                    <Download className="h-3 w-3" />
                    <span>Download compute.json</span>
                  </button>
                </div>
              </div>
              <pre
                aria-label="Generated compute.json preview"
                className="flex-1 overflow-auto p-3.5 font-mono text-[11.5px] leading-relaxed text-foreground whitespace-pre"
              >
                {generatedJson}
              </pre>
            </div>
          </div>

          <DialogFooter>
            <button
              type="button"
              onClick={() => setExportOpen(false)}
              className="h-8 border border-border bg-background px-3 text-[12px] text-muted-foreground hover:text-foreground"
            >
              Close
            </button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
