import { useState, type FormEvent } from 'react';
import { Loader2, Plus, RefreshCw, Trash2, Zap } from 'lucide-react';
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
import { RuntimeBadge, StatusBadge } from '@/components/status-badge';
import { api, errorMessage } from '@/lib/api';
import type { Job, RuntimeKind } from '@/lib/types';

export function JobsPage({
  jobs,
  loading,
  onRefresh,
}: {
  jobs: Job[];
  loading: boolean;
  onRefresh: (silent?: boolean) => Promise<void>;
}) {
  const [createOpen, setCreateOpen] = useState(false);

  async function handleDelete(job: Job) {
    try {
      await api.deleteJob(job.id);
      toast.success(`Deleted job ${job.name}`);
      await onRefresh(true);
    } catch (err) {
      toast.error('Failed to delete job', { description: errorMessage(err) });
    }
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">Jobs</h1>
          <p className="text-sm text-muted-foreground">
            Run bounded commands inside ephemeral sandboxes with retries and artifact outputs.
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
            Create Job
          </Button>
        </div>
      </div>

      <Card className="overflow-hidden">
        {loading && jobs.length === 0 ? (
          <div className="p-4 space-y-2">
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-full" />
          </div>
        ) : jobs.length === 0 ? (
          <EmptyState
            icon={Zap}
            title="No jobs yet"
            description="Submit a bounded job to execute commands inside an ephemeral sandbox."
            action={
              <Button type="button" size="sm" onClick={() => setCreateOpen(true)}>
                <Plus className="mr-1.5 h-3.5 w-3.5" />
                Create Job
              </Button>
            }
          />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>Runtime</TableHead>
                <TableHead>Command</TableHead>
                <TableHead>Attempts</TableHead>
                <TableHead>Phase</TableHead>
                <TableHead>Exit Code</TableHead>
                <TableHead className="text-right">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {jobs.map((job) => (
                <TableRow key={job.id}>
                  <TableCell>
                    <div className="font-medium text-sm">{job.name}</div>
                    <div className="font-mono text-[11px] text-muted-foreground">
                      {job.id}
                    </div>
                  </TableCell>
                  <TableCell>
                    <RuntimeBadge runtime={job.spec.template.runtime} />
                  </TableCell>
                  <TableCell className="font-mono text-xs max-w-[280px] truncate">
                    {job.spec.command?.join(' ') || '—'}
                  </TableCell>
                  <TableCell className="font-mono text-xs tabular">
                    {job.status.attempts}
                    {job.spec.retries ? ` / ${job.spec.retries}` : ''}
                  </TableCell>
                  <TableCell>
                    <StatusBadge status={job.status.phase} />
                  </TableCell>
                  <TableCell className="font-mono text-xs tabular">
                    {job.status.exit_code !== null && job.status.exit_code !== undefined
                      ? job.status.exit_code
                      : '—'}
                  </TableCell>
                  <TableCell className="text-right">
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      className="h-7 w-7 text-muted-foreground hover:text-destructive"
                      aria-label={`Delete job ${job.name}`}
                      onClick={() => void handleDelete(job)}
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

      <CreateJobDialog
        open={createOpen}
        onOpenChange={setCreateOpen}
        onCreated={() => void onRefresh(true)}
      />
    </div>
  );
}

function CreateJobDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: () => void;
}) {
  const [name, setName] = useState('');
  const [runtime, setRuntime] = useState<RuntimeKind>('firecracker');
  const [imageRef, setImageRef] = useState('ubuntu-24.04');
  const [command, setCommand] = useState('echo hello');
  const [retries, setRetries] = useState('1');
  const [submitting, setSubmitting] = useState(false);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!name.trim()) return;
    setSubmitting(true);
    try {
      const args = command.trim() ? ['/bin/sh', '-c', command.trim()] : undefined;
      const defaultImage = runtime === 'podman' ? 'ubuntu:24.04' : 'ubuntu-24.04';
      await api.createJob({
        name: name.trim(),
        spec: {
          command: args,
          retries: Math.max(0, Math.round(Number(retries) || 0)),
          template: {
            desired_state: 'Running',
            runtime,
            image_ref: imageRef.trim() || defaultImage,
            resources: {
              requests: { milli_vcpu: 1000, memory_mb: 512, disk_mb: 2048 },
              limits: { milli_vcpu: 1000, memory_mb: 512, disk_mb: 2048 },
            },
          },
        },
      });
      toast.success(`Job ${name.trim()} created`);
      setName('');
      onOpenChange(false);
      onCreated();
    } catch (err) {
      toast.error('Failed to create job', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Create Job</DialogTitle>
          <DialogDescription>
            Execute a bounded shell command inside an ephemeral sandbox.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="job-name">Name</Label>
              <Input
                id="job-name"
                placeholder="build-nightly"
                value={name}
                onChange={(e) => setName(e.target.value)}
                required
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="job-runtime">Runtime</Label>
              <Select
                value={runtime}
                onValueChange={(v) => {
                  const next = v as RuntimeKind;
                  setRuntime(next);
                  if (next === 'podman' && imageRef === 'ubuntu-24.04') {
                    setImageRef('ubuntu:24.04');
                  } else if (next !== 'podman' && imageRef === 'ubuntu:24.04') {
                    setImageRef('ubuntu-24.04');
                  }
                }}
              >
                <SelectTrigger id="job-runtime">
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
          <div className="grid grid-cols-3 gap-3">
            <div className="col-span-2 space-y-1.5">
              <Label htmlFor="job-image">Image Ref</Label>
              <Input
                id="job-image"
                value={imageRef}
                onChange={(e) => setImageRef(e.target.value)}
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="job-retries">Retries</Label>
              <Input
                id="job-retries"
                type="number"
                min="0"
                value={retries}
                onChange={(e) => setRetries(e.target.value)}
              />
            </div>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="job-cmd">Command</Label>
            <Input
              id="job-cmd"
              value={command}
              onChange={(e) => setCommand(e.target.value)}
              className="font-mono text-xs"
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
