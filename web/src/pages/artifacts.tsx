import { useState, type FormEvent } from 'react';
import {
  ArrowLeftRight,
  Box,
  Loader2,
  Plus,
  RefreshCw,
  Trash2,
} from 'lucide-react';
import { toast } from 'sonner';

import { Badge } from '@/components/ui/badge';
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
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { EmptyState } from '@/components/empty-state';
import { StatusBadge } from '@/components/status-badge';
import { api, errorMessage } from '@/lib/api';
import { formatBytes, shortDigest } from '@/lib/format';
import type {
  Artifact,
  Migration,
  MigrationStrategy,
  Node,
  Sandbox,
} from '@/lib/types';

export function ArtifactsPage({
  artifacts,
  migrations,
  sandboxes,
  nodes,
  loading,
  onRefresh,
}: {
  artifacts: Artifact[];
  migrations: Migration[];
  sandboxes: Sandbox[];
  nodes: Node[];
  loading: boolean;
  onRefresh: (silent?: boolean) => Promise<void>;
}) {
  const [migOpen, setMigOpen] = useState(false);

  async function deleteArtifact(a: Artifact) {
    try {
      await api.deleteArtifact(a.id);
      toast.success(`Deleted artifact ${a.name}`);
      await onRefresh(true);
    } catch (err) {
      toast.error('Failed to delete artifact', { description: errorMessage(err) });
    }
  }

  async function deleteMigration(m: Migration) {
    try {
      await api.deleteMigration(m.id);
      toast.success(`Deleted migration ${m.name}`);
      await onRefresh(true);
    } catch (err) {
      toast.error('Failed to delete migration', { description: errorMessage(err) });
    }
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">
            Artifacts &amp; Migrations
          </h1>
          <p className="text-sm text-muted-foreground">
            Content-addressed SHA-256 artifacts and cross-node sandbox migrations.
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
          <Button type="button" size="sm" onClick={() => setMigOpen(true)}>
            <Plus className="mr-1.5 h-3.5 w-3.5" />
            Create Migration
          </Button>
        </div>
      </div>

      <Tabs defaultValue="artifacts" className="space-y-4">
        <TabsList>
          <TabsTrigger value="artifacts">Artifacts ({artifacts.length})</TabsTrigger>
          <TabsTrigger value="migrations">Migrations ({migrations.length})</TabsTrigger>
        </TabsList>

        <TabsContent value="artifacts">
          <Card className="overflow-hidden">
            {loading && artifacts.length === 0 ? (
              <div className="p-4 space-y-2">
                <Skeleton className="h-9 w-full" />
                <Skeleton className="h-9 w-full" />
              </div>
            ) : artifacts.length === 0 ? (
              <EmptyState
                icon={Box}
                title="No artifacts registered"
                description="Content-addressed rootfs, kernel, OCI, and snapshot artifacts will appear here."
              />
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Name</TableHead>
                    <TableHead>Kind</TableHead>
                    <TableHead>Digest</TableHead>
                    <TableHead>Size</TableHead>
                    <TableHead>Cached Nodes</TableHead>
                    <TableHead>Phase</TableHead>
                    <TableHead className="text-right">Actions</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {artifacts.map((art) => (
                    <TableRow key={art.id}>
                      <TableCell>
                        <div className="font-medium text-sm">{art.name}</div>
                        <div className="font-mono text-[11px] text-muted-foreground">
                          {art.id}
                        </div>
                      </TableCell>
                      <TableCell>
                        <Badge variant="outline" className="font-mono text-[11px]">
                          {art.spec.kind}
                        </Badge>
                      </TableCell>
                      <TableCell
                        className="font-mono text-xs text-muted-foreground"
                        title={art.spec.digest}
                      >
                        {shortDigest(art.spec.digest)}
                      </TableCell>
                      <TableCell className="font-mono text-xs tabular">
                        {formatBytes(art.spec.size_bytes)}
                      </TableCell>
                      <TableCell className="font-mono text-xs tabular">
                        {art.status.cached_nodes?.length ?? 0}
                      </TableCell>
                      <TableCell>
                        <StatusBadge status={art.status.phase} />
                      </TableCell>
                      <TableCell className="text-right">
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          className="h-7 w-7 text-muted-foreground hover:text-destructive"
                          aria-label={`Delete artifact ${art.name}`}
                          onClick={() => void deleteArtifact(art)}
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </Button>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </Card>
        </TabsContent>

        <TabsContent value="migrations">
          <Card className="overflow-hidden">
            {loading && migrations.length === 0 ? (
              <div className="p-4 space-y-2">
                <Skeleton className="h-9 w-full" />
                <Skeleton className="h-9 w-full" />
              </div>
            ) : migrations.length === 0 ? (
              <EmptyState
                icon={ArrowLeftRight}
                title="No migrations yet"
                description="Schedule a cold or pre-copy migration to move a sandbox between nodes."
                action={
                  <Button type="button" size="sm" onClick={() => setMigOpen(true)}>
                    <Plus className="mr-1.5 h-3.5 w-3.5" />
                    Create Migration
                  </Button>
                }
              />
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Name</TableHead>
                    <TableHead>Sandbox</TableHead>
                    <TableHead>Source → Target</TableHead>
                    <TableHead>Strategy</TableHead>
                    <TableHead>Transferred</TableHead>
                    <TableHead>Phase</TableHead>
                    <TableHead className="text-right">Actions</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {migrations.map((mig) => (
                    <TableRow key={mig.id}>
                      <TableCell>
                        <div className="font-medium text-sm">{mig.name}</div>
                        <div className="font-mono text-[11px] text-muted-foreground">
                          {mig.id}
                        </div>
                      </TableCell>
                      <TableCell className="font-mono text-xs">
                        {mig.spec.sandbox_id}
                      </TableCell>
                      <TableCell className="font-mono text-xs">
                        {mig.status.source_node_id || '—'} →{' '}
                        {mig.status.target_node_id || mig.spec.target_node_id || 'auto'}
                      </TableCell>
                      <TableCell className="text-xs">{mig.spec.strategy}</TableCell>
                      <TableCell className="font-mono text-xs tabular">
                        {formatBytes(mig.status.bytes_transferred)}
                        {mig.status.total_bytes > 0
                          ? ` / ${formatBytes(mig.status.total_bytes)}`
                          : ''}
                      </TableCell>
                      <TableCell>
                        <StatusBadge status={mig.status.phase} />
                      </TableCell>
                      <TableCell className="text-right">
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          className="h-7 w-7 text-muted-foreground hover:text-destructive"
                          aria-label={`Delete migration ${mig.name}`}
                          onClick={() => void deleteMigration(mig)}
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </Button>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </Card>
        </TabsContent>
      </Tabs>

      <CreateMigrationDialog
        open={migOpen}
        onOpenChange={setMigOpen}
        sandboxes={sandboxes}
        nodes={nodes}
        onCreated={() => void onRefresh(true)}
      />
    </div>
  );
}

function CreateMigrationDialog({
  open,
  onOpenChange,
  sandboxes,
  nodes,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  sandboxes: Sandbox[];
  nodes: Node[];
  onCreated: () => void;
}) {
  const [name, setName] = useState('');
  const [sandboxId, setSandboxId] = useState('');
  const [targetNodeId, setTargetNodeId] = useState('auto');
  const [strategy, setStrategy] = useState<MigrationStrategy>('Cold');
  const [submitting, setSubmitting] = useState(false);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!sandboxId) {
      toast.error('Select a sandbox to migrate');
      return;
    }
    setSubmitting(true);
    try {
      await api.createMigration({
        name: name.trim() || `mig-${sandboxId}`,
        spec: {
          sandbox_id: sandboxId,
          target_node_id: targetNodeId !== 'auto' ? targetNodeId : undefined,
          strategy,
        },
      });
      toast.success('Migration scheduled');
      setName('');
      onOpenChange(false);
      onCreated();
    } catch (err) {
      toast.error('Failed to create migration', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Create Migration</DialogTitle>
          <DialogDescription>
            Move a sandbox and its state to another node.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="mig-sandbox">Sandbox</Label>
            <Select value={sandboxId} onValueChange={setSandboxId}>
              <SelectTrigger id="mig-sandbox">
                <SelectValue placeholder="Select sandbox" />
              </SelectTrigger>
              <SelectContent>
                {sandboxes.map((s) => (
                  <SelectItem key={s.id} value={s.id}>
                    {s.name} ({s.binding?.node_id || 'unbound'})
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="mig-target">Target Node</Label>
            <Select value={targetNodeId} onValueChange={setTargetNodeId}>
              <SelectTrigger id="mig-target">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="auto">Auto-schedule</SelectItem>
                {nodes.map((n) => (
                  <SelectItem key={n.id} value={n.id}>
                    {n.name} ({n.id})
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="mig-strategy">Strategy</Label>
            <Select
              value={strategy}
              onValueChange={(v) => setStrategy(v as MigrationStrategy)}
            >
              <SelectTrigger id="mig-strategy">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="Cold">Cold</SelectItem>
                <SelectItem value="PreCopy">PreCopy</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="mig-name">Name (optional)</Label>
            <Input
              id="mig-name"
              placeholder="mig-dev-box-01"
              value={name}
              onChange={(e) => setName(e.target.value)}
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
