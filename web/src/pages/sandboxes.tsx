import { useMemo, useState, type FormEvent } from 'react';
import {
  Box,
  Cpu,
  Flame,
  HardDrive,
  Layers,
  Loader2,
  MemoryStick,
  Moon,
  Pause,
  Play,
  Plus,
  RefreshCw,
  Search,
  Server,
  Square,
  Terminal,
  Trash2,
  X,
} from 'lucide-react';
import { toast } from 'sonner';

import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog';
import { Button } from '@/components/ui/button';
import { Card } from '@/components/ui/card';
import { Checkbox } from '@/components/ui/checkbox';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select';
import { Skeleton } from '@/components/ui/skeleton';
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table';
import { EmptyState } from '@/components/empty-state';
import { SandboxConsoleDialog } from '@/components/sandbox-console-dialog';
import { SandboxDetailDrawer } from '@/components/sandbox-detail-drawer';
import { StatCard } from '@/components/stat-card';
import { RuntimeBadge, StatusBadge } from '@/components/status-badge';
import { api, errorMessage } from '@/lib/api';
import { clampPercent, formatDiskMB, formatMemory, formatMilliVCPU } from '@/lib/format';
import type {
  ClusterOverview,
  Network,
  RuntimeKind,
  Sandbox,
  Volume,
} from '@/lib/types';

type BulkActionKind = 'start' | 'stop' | 'pause' | 'resume' | 'delete';

const RUNTIME_PRESETS: Record<
  RuntimeKind,
  {
    title: string;
    subtitle: string;
    icon: typeof Flame;
    image_ref: string;
    vcpus: string;
    memoryMB: string;
    diskMB: string;
  }
> = {
  firecracker: {
    title: 'Firecracker MicroVM',
    subtitle: 'Fast KVM microVM',
    icon: Flame,
    image_ref: 'ubuntu-24.04',
    vcpus: '2',
    memoryMB: '1024',
    diskMB: '8192',
  },
  qemu: {
    title: 'QEMU Full VM',
    subtitle: 'Full virtualization',
    icon: Server,
    image_ref: 'ubuntu-24.04',
    vcpus: '2',
    memoryMB: '2048',
    diskMB: '10240',
  },
  podman: {
    title: 'Podman Container',
    subtitle: 'Lightweight OCI',
    icon: Box,
    image_ref: 'docker.io/library/alpine:3.20',
    vcpus: '1',
    memoryMB: '512',
    diskMB: '2048',
  },
};

export function SandboxesPage({
  overview,
  sandboxes,
  networks,
  volumes,
  loading,
  error,
  onRefresh,
}: {
  overview: ClusterOverview | null;
  sandboxes: Sandbox[];
  networks: Network[];
  volumes: Volume[];
  loading: boolean;
  error: string | null;
  onRefresh: (silent?: boolean) => Promise<void>;
}) {
  const [search, setSearch] = useState('');
  const [runtimeFilter, setRuntimeFilter] = useState<string>('all');
  const [createOpen, setCreateOpen] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<Sandbox | null>(null);
  const [bulkDeleteOpen, setBulkDeleteOpen] = useState(false);
  const [consoleTarget, setConsoleTarget] = useState<Sandbox | null>(null);
  const [detailId, setDetailId] = useState<string | null>(null);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [bulkBusy, setBulkBusy] = useState(false);
  const [selectedIds, setSelectedIds] = useState<Set<string>>(() => new Set());

  const filtered = useMemo(() => {
    const q = search.trim().toLowerCase();
    return sandboxes.filter((s) => {
      if (runtimeFilter !== 'all' && s.spec.runtime !== runtimeFilter) {
        return false;
      }
      if (!q) return true;
      return (
        s.name.toLowerCase().includes(q) ||
        s.id.toLowerCase().includes(q) ||
        (s.binding?.node_id ?? '').toLowerCase().includes(q) ||
        (s.status.endpoints?.overlay_ip ?? '').toLowerCase().includes(q) ||
        (s.status.phase ?? '').toLowerCase().includes(q)
      );
    });
  }, [sandboxes, search, runtimeFilter]);

  const detailSandbox = useMemo(
    () => (detailId ? sandboxes.find((s) => s.id === detailId) ?? null : null),
    [detailId, sandboxes],
  );

  const visibleSelectedCount = useMemo(
    () => filtered.filter((s) => selectedIds.has(s.id)).length,
    [filtered, selectedIds],
  );

  const allVisibleSelected =
    filtered.length > 0 && visibleSelectedCount === filtered.length;
  const someVisibleSelected =
    visibleSelectedCount > 0 && visibleSelectedCount < filtered.length;

  function toggleSelectAll(checked: boolean) {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (checked) {
        for (const s of filtered) next.add(s.id);
      } else {
        for (const s of filtered) next.delete(s.id);
      }
      return next;
    });
  }

  function toggleSelectOne(id: string, checked: boolean) {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (checked) next.add(id);
      else next.delete(id);
      return next;
    });
  }

  async function runAction(
    sbx: Sandbox,
    label: string,
    fn: () => Promise<unknown>,
  ) {
    setBusyId(sbx.id);
    const toastId = toast.loading(`${label} ${sbx.name}…`);
    try {
      await fn();
      toast.success(`${sbx.name}: ${label} requested`, { id: toastId });
      await onRefresh(true);
    } catch (err) {
      toast.error(`Failed to ${label.toLowerCase()} ${sbx.name}`, {
        id: toastId,
        description: errorMessage(err),
      });
    } finally {
      setBusyId(null);
    }
  }

  async function runBulkAction(action: BulkActionKind) {
    const ids = Array.from(selectedIds);
    if (ids.length === 0) return;
    setBulkBusy(true);
    const label = action.charAt(0).toUpperCase() + action.slice(1);
    const toastId = toast.loading(`${label} ${ids.length} sandboxes…`);
    try {
      const res = await api.bulkSandboxAction({
        action,
        sandbox_ids: ids,
      });
      const okCount = res.succeeded?.length ?? 0;
      const errCount = res.errors?.length ?? 0;
      if (errCount > 0) {
        toast.warning(`${label}: ${okCount} succeeded, ${errCount} failed`, {
          id: toastId,
          description: res.errors?.map((e) => `${e.name || e.id}: ${e.error}`).join('; '),
        });
      } else {
        toast.success(`${label}: ${okCount} sandbox${okCount === 1 ? '' : 'es'} requested`, {
          id: toastId,
        });
      }
      setSelectedIds(new Set());
      await onRefresh(true);
    } catch (err) {
      toast.error(`Bulk ${action} failed`, {
        id: toastId,
        description: errorMessage(err),
      });
    } finally {
      setBulkBusy(false);
    }
  }

  const allocatableCPU = overview?.allocatable.milli_vcpu ?? 0;
  const allocatedCPU = overview?.allocated.milli_vcpu ?? 0;
  const allocatableMem = overview?.allocatable.memory_mb ?? 0;
  const allocatedMem = overview?.allocated.memory_mb ?? 0;
  const allocatableDisk = overview?.allocatable.disk_mb ?? 0;
  const allocatedDisk = overview?.allocated.disk_mb ?? 0;

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">Overview &amp; Sandboxes</h1>
          <p className="text-sm text-muted-foreground">
            Cluster capacity and declarative isolated workloads across Firecracker, QEMU, and Podman.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => void onRefresh(false)}
          >
            <RefreshCw className="mr-1.5 h-3.5 w-3.5" />
            Refresh
          </Button>
          <Button type="button" size="sm" onClick={() => setCreateOpen(true)}>
            <Plus className="mr-1.5 h-3.5 w-3.5" />
            Create Sandbox
          </Button>
        </div>
      </div>

      {error ? (
        <div
          role="alert"
          className="rounded-md border border-destructive/30 bg-destructive/10 px-4 py-3 text-sm text-destructive"
        >
          Failed to load cluster state: {error}
        </div>
      ) : null}

      <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
        <StatCard
          label="Sandboxes"
          value={overview?.sandboxes_running ?? 0}
          suffix={`/ ${overview?.sandboxes_total ?? sandboxes.length} total`}
          icon={Layers}
          detail={`${overview?.nodes_ready ?? 0}/${overview?.nodes_total ?? 0} nodes ready · ${overview?.jobs_active ?? 0} active jobs`}
        />
        <StatCard
          label="CPU Allocated"
          value={formatMilliVCPU(allocatedCPU)}
          suffix={`/ ${formatMilliVCPU(allocatableCPU)}`}
          icon={Cpu}
          progress={clampPercent(allocatedCPU, allocatableCPU)}
          detail={`${clampPercent(allocatedCPU, allocatableCPU)}% of allocatable capacity`}
        />
        <StatCard
          label="Memory Allocated"
          value={formatMemory(allocatedMem)}
          suffix={`/ ${formatMemory(allocatableMem)}`}
          icon={MemoryStick}
          progress={clampPercent(allocatedMem, allocatableMem)}
          detail={`${clampPercent(allocatedMem, allocatableMem)}% of allocatable capacity`}
        />
        <StatCard
          label="Disk Allocated"
          value={formatDiskMB(allocatedDisk)}
          suffix={`/ ${formatDiskMB(allocatableDisk)}`}
          icon={HardDrive}
          progress={clampPercent(allocatedDisk, allocatableDisk)}
          detail={`${clampPercent(allocatedDisk, allocatableDisk)}% of allocatable capacity`}
        />
      </div>

      {selectedIds.size > 0 ? (
        <div
          role="toolbar"
          aria-label="Bulk sandbox actions"
          className="sticky top-2 z-20 flex flex-wrap items-center justify-between gap-2 rounded-lg border border-primary/30 bg-card/95 px-4 py-2.5 shadow-md backdrop-blur"
        >
          <span className="text-xs font-medium">
            {selectedIds.size} selected
          </span>
          <div className="flex flex-wrap items-center gap-1.5">
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 text-xs"
              disabled={bulkBusy}
              onClick={() => void runBulkAction('start')}
            >
              <Play className="mr-1 h-3 w-3" />
              Start All
            </Button>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 text-xs"
              disabled={bulkBusy}
              onClick={() => void runBulkAction('stop')}
            >
              <Square className="mr-1 h-3 w-3" />
              Stop All
            </Button>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 text-xs"
              disabled={bulkBusy}
              onClick={() => void runBulkAction('pause')}
            >
              <Pause className="mr-1 h-3 w-3" />
              Pause All
            </Button>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 text-xs"
              disabled={bulkBusy}
              onClick={() => void runBulkAction('resume')}
            >
              <Play className="mr-1 h-3 w-3" />
              Resume All
            </Button>
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 text-xs text-destructive hover:text-destructive"
              disabled={bulkBusy}
              onClick={() => setBulkDeleteOpen(true)}
            >
              <Trash2 className="mr-1 h-3 w-3" />
              Delete All
            </Button>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-7 text-xs"
              disabled={bulkBusy}
              onClick={() => setSelectedIds(new Set())}
            >
              <X className="mr-1 h-3 w-3" />
              Clear selection
            </Button>
          </div>
        </div>
      ) : null}

      <Card className="overflow-hidden">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border p-4">
          <div className="relative flex-1 min-w-[200px] max-w-sm">
            <Search className="pointer-events-none absolute left-2.5 top-2.5 h-3.5 w-3.5 text-muted-foreground" />
            <Input
              placeholder="Filter by name, node, IP, phase…"
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              className="pl-8 h-8 text-xs"
              aria-label="Filter sandboxes"
            />
          </div>
          <Select value={runtimeFilter} onValueChange={setRuntimeFilter}>
            <SelectTrigger className="w-[150px] h-8 text-xs" aria-label="Filter by runtime">
              <SelectValue placeholder="All runtimes" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="all">All runtimes</SelectItem>
              <SelectItem value="firecracker">Firecracker</SelectItem>
              <SelectItem value="qemu">QEMU</SelectItem>
              <SelectItem value="podman">Podman</SelectItem>
            </SelectContent>
          </Select>
        </div>

        {loading && sandboxes.length === 0 ? (
          <div className="p-4 space-y-2">
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-full" />
          </div>
        ) : filtered.length === 0 ? (
          <EmptyState
            icon={Layers}
            title={sandboxes.length === 0 ? 'No sandboxes yet' : 'No matching sandboxes'}
            description={
              sandboxes.length === 0
                ? 'Create your first isolated microVM or container sandbox.'
                : 'Try adjusting your search or runtime filter.'
            }
            action={
              sandboxes.length === 0 ? (
                <Button type="button" size="sm" onClick={() => setCreateOpen(true)}>
                  <Plus className="mr-1.5 h-3.5 w-3.5" />
                  Create Sandbox
                </Button>
              ) : undefined
            }
          />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead className="w-10">
                  <Checkbox
                    aria-label="Select all sandboxes"
                    checked={
                      allVisibleSelected
                        ? true
                        : someVisibleSelected
                          ? 'indeterminate'
                          : false
                    }
                    onCheckedChange={(checked) => toggleSelectAll(checked === true)}
                  />
                </TableHead>
                <TableHead>Name</TableHead>
                <TableHead>Runtime</TableHead>
                <TableHead>Phase</TableHead>
                <TableHead>Desired</TableHead>
                <TableHead>Gen</TableHead>
                <TableHead>Node</TableHead>
                <TableHead>Overlay IP</TableHead>
                <TableHead className="text-right">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {filtered.map((sbx) => {
                const phase = (sbx.status.phase || '').toLowerCase();
                const isRunning = phase === 'running';
                const isSuspended =
                  phase === 'suspended' ||
                  phase === 'paused' ||
                  phase === 'hibernated';
                const isBusy = busyId === sbx.id;
                const isSelected = selectedIds.has(sbx.id);

                return (
                  <TableRow
                    key={sbx.id}
                    className="cursor-pointer"
                    data-state={isSelected ? 'selected' : undefined}
                    onClick={() => setDetailId(sbx.id)}
                  >
                    <TableCell onClick={(e) => e.stopPropagation()}>
                      <Checkbox
                        aria-label={`Select ${sbx.name}`}
                        checked={isSelected}
                        onCheckedChange={(checked) =>
                          toggleSelectOne(sbx.id, checked === true)
                        }
                      />
                    </TableCell>
                    <TableCell>
                      <div className="font-medium text-sm">{sbx.name}</div>
                      <div className="font-mono text-[11px] text-muted-foreground">
                        {sbx.id}
                      </div>
                    </TableCell>
                    <TableCell>
                      <RuntimeBadge runtime={sbx.spec.runtime} />
                    </TableCell>
                    <TableCell>
                      <StatusBadge status={sbx.status.phase} />
                    </TableCell>
                    <TableCell className="text-xs text-muted-foreground">
                      {sbx.spec.desired_state}
                    </TableCell>
                    <TableCell className="font-mono text-xs tabular text-muted-foreground">
                      {sbx.status.observed_generation}/{sbx.generation}
                    </TableCell>
                    <TableCell className="font-mono text-xs text-muted-foreground">
                      {sbx.binding?.node_id || '—'}
                    </TableCell>
                    <TableCell className="font-mono text-xs tabular">
                      {sbx.status.endpoints?.overlay_ip || '—'}
                    </TableCell>
                    <TableCell onClick={(e) => e.stopPropagation()}>
                      <div className="flex items-center justify-end gap-1">
                        {isRunning ? (
                          <>
                            <Button
                              type="button"
                              variant="ghost"
                              size="icon"
                              className="h-7 w-7"
                              disabled={isBusy}
                              title="Open interactive console"
                              aria-label={`Console ${sbx.name}`}
                              onClick={() => setConsoleTarget(sbx)}
                            >
                              <Terminal className="h-3.5 w-3.5" />
                            </Button>
                            <Button
                              type="button"
                              variant="ghost"
                              size="icon"
                              className="h-7 w-7"
                              disabled={isBusy}
                              title="Pause sandbox"
                              aria-label={`Pause ${sbx.name}`}
                              onClick={() =>
                                void runAction(sbx, 'Pause', () =>
                                  api.pauseSandbox(sbx.id),
                                )
                              }
                            >
                              <Pause className="h-3.5 w-3.5" />
                            </Button>
                            <Button
                              type="button"
                              variant="ghost"
                              size="icon"
                              className="h-7 w-7"
                              disabled={isBusy}
                              title="Hibernate sandbox"
                              aria-label={`Hibernate ${sbx.name}`}
                              onClick={() =>
                                void runAction(sbx, 'Hibernate', () =>
                                  api.hibernateSandbox(sbx.id),
                                )
                              }
                            >
                              <Moon className="h-3.5 w-3.5" />
                            </Button>
                            <Button
                              type="button"
                              variant="ghost"
                              size="icon"
                              className="h-7 w-7"
                              disabled={isBusy}
                              title="Stop sandbox"
                              aria-label={`Stop ${sbx.name}`}
                              onClick={() =>
                                void runAction(sbx, 'Stop', () =>
                                  api.stopSandbox(sbx.id),
                                )
                              }
                            >
                              <Square className="h-3.5 w-3.5" />
                            </Button>
                          </>
                        ) : isSuspended ? (
                          <Button
                            type="button"
                            variant="ghost"
                            size="icon"
                            className="h-7 w-7"
                            disabled={isBusy}
                            title="Resume sandbox"
                            aria-label={`Resume ${sbx.name}`}
                            onClick={() =>
                              void runAction(sbx, 'Resume', () =>
                                api.resumeSandbox(sbx.id),
                              )
                            }
                          >
                            <Play className="h-3.5 w-3.5" />
                          </Button>
                        ) : (
                          <Button
                            type="button"
                            variant="ghost"
                            size="icon"
                            className="h-7 w-7"
                            disabled={isBusy}
                            title="Start sandbox"
                            aria-label={`Start ${sbx.name}`}
                            onClick={() =>
                              void runAction(sbx, 'Start', () =>
                                api.startSandbox(sbx.id),
                              )
                            }
                          >
                            <Play className="h-3.5 w-3.5" />
                          </Button>
                        )}
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          className="h-7 w-7 text-muted-foreground hover:text-destructive"
                          disabled={isBusy}
                          title="Delete sandbox"
                          aria-label={`Delete ${sbx.name}`}
                          onClick={() => setDeleteTarget(sbx)}
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
      </Card>

      <SandboxDetailDrawer
        sandbox={detailSandbox}
        open={detailSandbox !== null}
        busy={detailSandbox !== null && busyId === detailSandbox.id}
        onOpenChange={(open) => {
          if (!open) setDetailId(null);
        }}
        onOpenConsole={(sbx) => setConsoleTarget(sbx)}
        onAction={(sbx, label, fn) => void runAction(sbx, label, fn)}
        onDelete={(sbx) => setDeleteTarget(sbx)}
      />

      <CreateSandboxDialog
        open={createOpen}
        onOpenChange={setCreateOpen}
        networks={networks}
        volumes={volumes}
        onCreated={() => void onRefresh(true)}
      />

      <SandboxConsoleDialog
        sandbox={consoleTarget}
        open={consoleTarget !== null}
        onOpenChange={(open) => {
          if (!open) setConsoleTarget(null);
        }}
      />

      <AlertDialog
        open={deleteTarget !== null}
        onOpenChange={(open) => {
          if (!open) setDeleteTarget(null);
        }}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete sandbox?</AlertDialogTitle>
            <AlertDialogDescription>
              This will delete <span className="font-mono font-medium">{deleteTarget?.name}</span> ({deleteTarget?.id}).
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              onClick={() => {
                if (!deleteTarget) return;
                const target = deleteTarget;
                setDeleteTarget(null);
                if (detailId === target.id) setDetailId(null);
                void runAction(target, 'Delete', () => api.deleteSandbox(target.id));
              }}
            >
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      <AlertDialog open={bulkDeleteOpen} onOpenChange={setBulkDeleteOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete {selectedIds.size} sandboxes?</AlertDialogTitle>
            <AlertDialogDescription>
              This will permanently request deletion for all {selectedIds.size} selected sandboxes.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              onClick={() => {
                setBulkDeleteOpen(false);
                void runBulkAction('delete');
              }}
            >
              Delete All
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}

function CreateSandboxDialog({
  open,
  onOpenChange,
  networks,
  volumes,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  networks: Network[];
  volumes: Volume[];
  onCreated: () => void;
}) {
  const [name, setName] = useState('');
  const [count, setCount] = useState('1');
  const [runtime, setRuntime] = useState<RuntimeKind>('firecracker');
  const [imageRef, setImageRef] = useState(RUNTIME_PRESETS.firecracker.image_ref);
  const [vcpus, setVcpus] = useState(RUNTIME_PRESETS.firecracker.vcpus);
  const [memoryMB, setMemoryMB] = useState(RUNTIME_PRESETS.firecracker.memoryMB);
  const [diskMB, setDiskMB] = useState(RUNTIME_PRESETS.firecracker.diskMB);
  const [networkId, setNetworkId] = useState<string>('none');
  const [volumeId, setVolumeId] = useState<string>('none');
  const [mountPath, setMountPath] = useState('/data');
  const [submitting, setSubmitting] = useState(false);

  const parsedCount = Math.min(50, Math.max(1, Math.round(Number(count) || 1)));
  const previewPrefix = name.trim() || 'dev';

  function selectRuntime(next: RuntimeKind) {
    setRuntime(next);
    const preset = RUNTIME_PRESETS[next];
    setImageRef(preset.image_ref);
    setVcpus(preset.vcpus);
    setMemoryMB(preset.memoryMB);
    setDiskMB(preset.diskMB);
  }

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!name.trim()) {
      toast.error(parsedCount > 1 ? 'Name prefix is required' : 'Sandbox name is required');
      return;
    }
    const milliVcpu = Math.max(250, Math.round(Number(vcpus) * 1000) || 1000);
    const mem = Math.max(128, Math.round(Number(memoryMB)) || 512);
    const disk = Math.max(512, Math.round(Number(diskMB)) || 4096);
    const spec = {
      desired_state: 'Running' as const,
      runtime,
      image_ref: imageRef.trim() || RUNTIME_PRESETS[runtime].image_ref,
      resources: {
        requests: { milli_vcpu: milliVcpu, memory_mb: mem, disk_mb: disk },
        limits: { milli_vcpu: milliVcpu, memory_mb: mem, disk_mb: disk },
      },
      networks: networkId !== 'none' ? [{ network_id: networkId }] : undefined,
      volumes:
        volumeId !== 'none'
          ? [{ volume_id: volumeId, mount_path: mountPath.trim() || '/data' }]
          : undefined,
    };

    setSubmitting(true);
    try {
      if (parsedCount > 1) {
        const res = await api.bulkCreateSandboxes({
          name_prefix: name.trim(),
          count: parsedCount,
          spec,
        });
        const createdCount = res.created?.length ?? 0;
        const errCount = res.errors?.length ?? 0;
        if (errCount > 0) {
          toast.warning(`Created ${createdCount} sandboxes (${errCount} failed)`, {
            description: res.errors?.map((e) => `${e.name || e.id}: ${e.error}`).join('; '),
          });
        } else {
          toast.success(`Created ${createdCount} sandboxes (${name.trim()}-1 … ${name.trim()}-${parsedCount})`);
        }
      } else {
        await api.createSandbox({
          name: name.trim(),
          spec,
        });
        toast.success(`Sandbox ${name.trim()} created`);
      }
      setName('');
      setCount('1');
      onOpenChange(false);
      onCreated();
    } catch (err) {
      toast.error('Failed to create sandbox', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Create Sandbox</DialogTitle>
          <DialogDescription>
            Declare one or more isolated workloads. The scheduler binds them to compatible nodes automatically.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          {/* Runtime selector cards */}
          <div className="space-y-1.5">
            <Label>Runtime</Label>
            <div className="grid grid-cols-3 gap-2">
              {(Object.keys(RUNTIME_PRESETS) as RuntimeKind[]).map((key) => {
                const preset = RUNTIME_PRESETS[key];
                const Icon = preset.icon;
                const active = runtime === key;
                return (
                  <button
                    key={key}
                    type="button"
                    onClick={() => selectRuntime(key)}
                    aria-pressed={active}
                    className={`flex flex-col items-start gap-1 rounded-md border p-2.5 text-left transition-colors ${
                      active
                        ? 'border-primary bg-primary/10 text-foreground'
                        : 'border-border bg-background hover:bg-muted/50 text-muted-foreground'
                    }`}
                  >
                    <Icon className={`h-4 w-4 ${active ? 'text-primary' : ''}`} />
                    <span className="text-[11px] font-semibold leading-tight text-foreground">
                      {preset.title}
                    </span>
                    <span className="text-[10px] leading-tight text-muted-foreground">
                      {preset.subtitle}
                    </span>
                  </button>
                );
              })}
            </div>
          </div>

          <div className="grid grid-cols-3 gap-3">
            <div className="col-span-2 space-y-1.5">
              <Label htmlFor="sbx-name">
                {parsedCount > 1 ? 'Name Prefix' : 'Name'}
              </Label>
              <Input
                id="sbx-name"
                placeholder={parsedCount > 1 ? 'dev' : 'dev-box-01'}
                value={name}
                onChange={(e) => setName(e.target.value)}
                required
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="sbx-count">Count</Label>
              <Input
                id="sbx-count"
                type="number"
                min="1"
                max="50"
                value={count}
                onChange={(e) => setCount(e.target.value)}
              />
            </div>
          </div>

          {parsedCount > 1 ? (
            <p className="text-xs text-muted-foreground font-mono">
              Will create {previewPrefix}-1 … {previewPrefix}-{parsedCount} ({parsedCount} sandboxes)
            </p>
          ) : null}

          <div className="space-y-1.5">
            <Label htmlFor="sbx-image">Image Ref</Label>
            <Input
              id="sbx-image"
              placeholder={RUNTIME_PRESETS[runtime].image_ref}
              value={imageRef}
              onChange={(e) => setImageRef(e.target.value)}
            />
          </div>

          <div className="grid grid-cols-3 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="sbx-vcpu">vCPU</Label>
              <Input
                id="sbx-vcpu"
                type="number"
                min="0.25"
                step="0.25"
                value={vcpus}
                onChange={(e) => setVcpus(e.target.value)}
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="sbx-mem">Memory (MB)</Label>
              <Input
                id="sbx-mem"
                type="number"
                min="128"
                step="128"
                value={memoryMB}
                onChange={(e) => setMemoryMB(e.target.value)}
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="sbx-disk">Disk (MB)</Label>
              <Input
                id="sbx-disk"
                type="number"
                min="512"
                step="512"
                value={diskMB}
                onChange={(e) => setDiskMB(e.target.value)}
              />
            </div>
          </div>

          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="sbx-net">Network</Label>
              <Select value={networkId} onValueChange={setNetworkId}>
                <SelectTrigger id="sbx-net">
                  <SelectValue placeholder="None" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="none">None</SelectItem>
                  {networks.map((n) => (
                    <SelectItem key={n.id} value={n.id}>
                      {n.name} ({n.spec.cidr})
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="sbx-vol">Volume</Label>
              <Select value={volumeId} onValueChange={setVolumeId}>
                <SelectTrigger id="sbx-vol">
                  <SelectValue placeholder="None" />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="none">None</SelectItem>
                  {volumes.map((v) => (
                    <SelectItem key={v.id} value={v.id}>
                      {v.name} ({formatDiskMB(v.spec.size_mb)})
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>

          {volumeId !== 'none' ? (
            <div className="space-y-1.5">
              <Label htmlFor="sbx-mount">Volume Mount Path</Label>
              <Input
                id="sbx-mount"
                value={mountPath}
                onChange={(e) => setMountPath(e.target.value)}
              />
            </div>
          ) : null}

          <DialogFooter>
            <Button
              type="button"
              variant="outline"
              onClick={() => onOpenChange(false)}
              disabled={submitting}
            >
              Cancel
            </Button>
            <Button type="submit" disabled={submitting}>
              {submitting && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              {parsedCount > 1 ? `Create ${parsedCount}` : 'Create'}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
