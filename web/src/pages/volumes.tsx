import { useEffect, useState, type FormEvent } from 'react';
import {
  Camera,
  HardDrive,
  Loader2,
  Maximize2,
  Plus,
  RefreshCw,
  Trash2,
} from 'lucide-react';
import { toast } from 'sonner';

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
import { StatusBadge } from '@/components/status-badge';
import { api, errorMessage } from '@/lib/api';
import { formatDateTime, formatDiskMB } from '@/lib/format';
import type { Volume, VolumeSnapshot } from '@/lib/types';

export function VolumesPage({
  volumes,
  loading,
  onRefresh,
}: {
  volumes: Volume[];
  loading: boolean;
  onRefresh: (silent?: boolean) => Promise<void>;
}) {
  const [createOpen, setCreateOpen] = useState(false);
  const [resizeTarget, setResizeTarget] = useState<Volume | null>(null);
  const [snapshotTarget, setSnapshotTarget] = useState<Volume | null>(null);

  async function handleDelete(vol: Volume) {
    try {
      await api.deleteVolume(vol.id);
      toast.success(`Deleted volume ${vol.name}`);
      await onRefresh(true);
    } catch (err) {
      toast.error('Failed to delete volume', { description: errorMessage(err) });
    }
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">Volumes</h1>
          <p className="text-sm text-muted-foreground">
            Persistent block volumes with online resizing and point-in-time snapshots.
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
            Create Volume
          </Button>
        </div>
      </div>

      <Card className="overflow-hidden">
        {loading && volumes.length === 0 ? (
          <div className="p-4 space-y-2">
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-full" />
          </div>
        ) : volumes.length === 0 ? (
          <EmptyState
            icon={HardDrive}
            title="No volumes yet"
            description="Create a persistent volume to attach stateful storage to sandboxes."
            action={
              <Button type="button" size="sm" onClick={() => setCreateOpen(true)}>
                <Plus className="mr-1.5 h-3.5 w-3.5" />
                Create Volume
              </Button>
            }
          />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>StorageClass</TableHead>
                <TableHead>Size</TableHead>
                <TableHead>Node Affinity</TableHead>
                <TableHead>Bound Node</TableHead>
                <TableHead>Phase</TableHead>
                <TableHead className="text-right">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {volumes.map((vol) => (
                <TableRow key={vol.id}>
                  <TableCell>
                    <div className="font-medium text-sm">{vol.name}</div>
                    <div className="font-mono text-[11px] text-muted-foreground">
                      {vol.id}
                    </div>
                  </TableCell>
                  <TableCell className="font-mono text-xs">
                    {vol.spec.storage_class || 'default'}
                  </TableCell>
                  <TableCell className="font-mono text-xs tabular">
                    {formatDiskMB(vol.spec.size_mb)}
                  </TableCell>
                  <TableCell className="font-mono text-xs text-muted-foreground">
                    {vol.spec.node_affinity || '—'}
                  </TableCell>
                  <TableCell className="font-mono text-xs text-muted-foreground">
                    {vol.binding?.node_id || '—'}
                  </TableCell>
                  <TableCell>
                    <StatusBadge status={vol.status.phase} />
                  </TableCell>
                  <TableCell>
                    <div className="flex items-center justify-end gap-1">
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7"
                        title="Resize volume"
                        aria-label={`Resize ${vol.name}`}
                        onClick={() => setResizeTarget(vol)}
                      >
                        <Maximize2 className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7"
                        title="Snapshots"
                        aria-label={`Snapshots for ${vol.name}`}
                        onClick={() => setSnapshotTarget(vol)}
                      >
                        <Camera className="h-3.5 w-3.5" />
                      </Button>
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7 text-muted-foreground hover:text-destructive"
                        title="Delete volume"
                        aria-label={`Delete ${vol.name}`}
                        onClick={() => void handleDelete(vol)}
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                      </Button>
                    </div>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </Card>

      <CreateVolumeDialog
        open={createOpen}
        onOpenChange={setCreateOpen}
        onCreated={() => void onRefresh(true)}
      />

      <ResizeVolumeDialog
        volume={resizeTarget}
        onOpenChange={(open) => {
          if (!open) setResizeTarget(null);
        }}
        onResized={() => void onRefresh(true)}
      />

      <VolumeSnapshotsDialog
        volume={snapshotTarget}
        onOpenChange={(open) => {
          if (!open) setSnapshotTarget(null);
        }}
      />
    </div>
  );
}

function CreateVolumeDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: () => void;
}) {
  const [name, setName] = useState('');
  const [storageClass, setStorageClass] = useState('local-ext4');
  const [sizeMB, setSizeMB] = useState('4096');
  const [nodeAffinity, setNodeAffinity] = useState('');
  const [submitting, setSubmitting] = useState(false);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!name.trim()) return;
    setSubmitting(true);
    try {
      await api.createVolume({
        name: name.trim(),
        spec: {
          storage_class: storageClass.trim() || undefined,
          size_mb: Math.max(128, Math.round(Number(sizeMB) || 1024)),
          node_affinity: nodeAffinity.trim() || undefined,
        },
      });
      toast.success(`Volume ${name.trim()} created`);
      setName('');
      onOpenChange(false);
      onCreated();
    } catch (err) {
      toast.error('Failed to create volume', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Create Volume</DialogTitle>
          <DialogDescription>Provision a new persistent block volume.</DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="vol-name">Name</Label>
            <Input
              id="vol-name"
              placeholder="pg-data"
              value={name}
              onChange={(e) => setName(e.target.value)}
              required
            />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="vol-class">StorageClass</Label>
              <Input
                id="vol-class"
                value={storageClass}
                onChange={(e) => setStorageClass(e.target.value)}
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="vol-size">Size (MB)</Label>
              <Input
                id="vol-size"
                type="number"
                min="128"
                step="128"
                value={sizeMB}
                onChange={(e) => setSizeMB(e.target.value)}
              />
            </div>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="vol-affinity">Node Affinity (optional)</Label>
            <Input
              id="vol-affinity"
              placeholder="node_..."
              value={nodeAffinity}
              onChange={(e) => setNodeAffinity(e.target.value)}
            />
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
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

function ResizeVolumeDialog({
  volume,
  onOpenChange,
  onResized,
}: {
  volume: Volume | null;
  onOpenChange: (open: boolean) => void;
  onResized: () => void;
}) {
  const [sizeMB, setSizeMB] = useState('');
  const [submitting, setSubmitting] = useState(false);

  useEffect(() => {
    if (volume) setSizeMB(String(volume.spec.size_mb + 1024));
  }, [volume]);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!volume) return;
    setSubmitting(true);
    try {
      await api.resizeVolume(volume.id, {
        size_mb: Math.round(Number(sizeMB)),
        resource_version: volume.resource_version,
      });
      toast.success(`Resized ${volume.name} to ${sizeMB} MB`);
      onOpenChange(false);
      onResized();
    } catch (err) {
      toast.error('Failed to resize volume', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={volume !== null} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-sm">
        <DialogHeader>
          <DialogTitle>Resize Volume</DialogTitle>
          <DialogDescription>
            Expand <span className="font-mono">{volume?.name}</span> (currently{' '}
            {volume ? formatDiskMB(volume.spec.size_mb) : '—'}).
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="resize-mb">New Size (MB)</Label>
            <Input
              id="resize-mb"
              type="number"
              min={(volume?.spec.size_mb ?? 0) + 1}
              value={sizeMB}
              onChange={(e) => setSizeMB(e.target.value)}
              required
            />
          </div>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => onOpenChange(false)}>
              Cancel
            </Button>
            <Button type="submit" disabled={submitting}>
              {submitting && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
              Resize
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function VolumeSnapshotsDialog({
  volume,
  onOpenChange,
}: {
  volume: Volume | null;
  onOpenChange: (open: boolean) => void;
}) {
  const [snapshots, setSnapshots] = useState<VolumeSnapshot[]>([]);
  const [name, setName] = useState('');
  const [submitting, setSubmitting] = useState(false);

  const load = async (volId: string) => {
    try {
      const res = await api.listVolumeSnapshots(volId);
      setSnapshots(res.items ?? []);
    } catch {
      setSnapshots([]);
    }
  };

  useEffect(() => {
    if (volume) void load(volume.id);
    else setSnapshots([]);
  }, [volume]);

  async function handleCreate(e: FormEvent) {
    e.preventDefault();
    if (!volume || !name.trim()) return;
    setSubmitting(true);
    try {
      await api.createVolumeSnapshot(volume.id, { name: name.trim() });
      toast.success(`Snapshot ${name.trim()} requested`);
      setName('');
      await load(volume.id);
    } catch (err) {
      toast.error('Failed to create snapshot', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={volume !== null} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Volume Snapshots</DialogTitle>
          <DialogDescription>
            Snapshots for <span className="font-mono">{volume?.name}</span>.
          </DialogDescription>
        </DialogHeader>

        <form onSubmit={handleCreate} className="flex items-center gap-2">
          <Input
            placeholder="snap-before-upgrade"
            value={name}
            onChange={(e) => setName(e.target.value)}
            required
          />
          <Button type="submit" size="sm" disabled={submitting}>
            {submitting ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : 'Snapshot'}
          </Button>
        </form>

        <div className="max-h-60 overflow-y-auto divide-y divide-border rounded-md border border-border">
          {snapshots.length === 0 ? (
            <div className="p-4 text-center text-xs text-muted-foreground">
              No snapshots yet.
            </div>
          ) : (
            snapshots.map((s) => (
              <div key={s.id} className="flex items-center justify-between p-3 text-xs">
                <div>
                  <div className="font-medium">{s.name}</div>
                  <div className="font-mono text-[11px] text-muted-foreground">
                    {s.id} · {formatDiskMB(s.status.size_mb)} · {formatDateTime(s.created_at)}
                  </div>
                </div>
                <StatusBadge status={s.status.phase} />
              </div>
            ))
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}
