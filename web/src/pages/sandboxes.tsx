import { useMemo, useState, type FormEvent } from 'react';
import {
  Cpu,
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
  Square,
  Terminal,
  Trash2,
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
  const [consoleTarget, setConsoleTarget] = useState<Sandbox | null>(null);
  const [busyId, setBusyId] = useState<string | null>(null);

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
                const isSuspended = phase === 'suspended' || phase === 'paused' || phase === 'hibernated';
                const isBusy = busyId === sbx.id;

                return (
                  <TableRow key={sbx.id}>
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
                    <TableCell>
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
                                void runAction(sbx, 'Pause', () => api.pauseSandbox(sbx.id))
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
                                void runAction(sbx, 'Stop', () => api.stopSandbox(sbx.id))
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
                              void runAction(sbx, 'Resume', () => api.resumeSandbox(sbx.id))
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
                              void runAction(sbx, 'Start', () => api.startSandbox(sbx.id))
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
                void runAction(target, 'Delete', () => api.deleteSandbox(target.id));
              }}
            >
              Delete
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
  const [runtime, setRuntime] = useState<RuntimeKind>('firecracker');
  const [imageRef, setImageRef] = useState('ubuntu:24.04');
  const [vcpus, setVcpus] = useState('2');
  const [memoryMB, setMemoryMB] = useState('1024');
  const [diskMB, setDiskMB] = useState('8192');
  const [networkId, setNetworkId] = useState<string>('none');
  const [volumeId, setVolumeId] = useState<string>('none');
  const [mountPath, setMountPath] = useState('/data');
  const [submitting, setSubmitting] = useState(false);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!name.trim()) {
      toast.error('Sandbox name is required');
      return;
    }
    const milliVcpu = Math.max(250, Math.round(Number(vcpus) * 1000) || 1000);
    const mem = Math.max(128, Math.round(Number(memoryMB)) || 512);
    const disk = Math.max(512, Math.round(Number(diskMB)) || 4096);

    setSubmitting(true);
    try {
      await api.createSandbox({
        name: name.trim(),
        spec: {
          desired_state: 'Running',
          runtime,
          image_ref: imageRef.trim() || 'ubuntu:24.04',
          resources: {
            requests: { milli_vcpu: milliVcpu, memory_mb: mem, disk_mb: disk },
            limits: { milli_vcpu: milliVcpu, memory_mb: mem, disk_mb: disk },
          },
          networks: networkId !== 'none' ? [{ network_id: networkId }] : undefined,
          volumes:
            volumeId !== 'none'
              ? [{ volume_id: volumeId, mount_path: mountPath.trim() || '/data' }]
              : undefined,
        },
      });
      toast.success(`Sandbox ${name.trim()} created`);
      setName('');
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
            Declare a new isolated workload. The scheduler binds it to a compatible node automatically.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="sbx-name">Name</Label>
              <Input
                id="sbx-name"
                placeholder="dev-box-01"
                value={name}
                onChange={(e) => setName(e.target.value)}
                required
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="sbx-runtime">Runtime</Label>
              <Select
                value={runtime}
                onValueChange={(v) => setRuntime(v as RuntimeKind)}
              >
                <SelectTrigger id="sbx-runtime">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="firecracker">Firecracker</SelectItem>
                  <SelectItem value="qemu">QEMU</SelectItem>
                  <SelectItem value="podman">Podman</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="sbx-image">Image Ref</Label>
            <Input
              id="sbx-image"
              placeholder="ubuntu:24.04"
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
              Create
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
