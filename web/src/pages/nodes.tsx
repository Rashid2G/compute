import { useEffect, useState, type FormEvent } from 'react';
import {
  Ban,
  CheckCircle2,
  Cpu,
  KeyRound,
  Loader2,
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
import { Skeleton } from '@/components/ui/skeleton';
import { CopyButton } from '@/components/copy-button';
import { EmptyState } from '@/components/empty-state';
import { ResourceBar } from '@/components/resource-bar';
import { RuntimeBadge, StatusBadge } from '@/components/status-badge';
import { api, errorMessage } from '@/lib/api';
import { formatDateTime, formatDiskMB, formatMemory, formatMilliVCPU } from '@/lib/format';
import type { CreateNodeTokenResponse, Node, NodeToken } from '@/lib/types';

export function NodesPage({
  nodes,
  loading,
  onRefresh,
}: {
  nodes: Node[];
  loading: boolean;
  onRefresh: (silent?: boolean) => Promise<void>;
}) {
  const [tokenOpen, setTokenOpen] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [tokens, setTokens] = useState<NodeToken[]>([]);

  const loadTokens = async () => {
    try {
      const res = await api.listNodeTokens();
      setTokens(res.items ?? []);
    } catch {
      // Non-admin users may receive 403 on node-tokens.
    }
  };

  useEffect(() => {
    void loadTokens();
  }, []);

  async function toggleCordon(node: Node) {
    setBusyId(node.id);
    const nextUnschedulable = !node.spec.unschedulable;
    try {
      await api.updateNode(node.id, {
        spec: { ...node.spec, unschedulable: nextUnschedulable },
        resource_version: node.resource_version,
      });
      toast.success(
        nextUnschedulable ? `Cordoned ${node.name}` : `Uncordoned ${node.name}`,
      );
      await onRefresh(true);
    } catch (err) {
      toast.error('Failed to update node', { description: errorMessage(err) });
    } finally {
      setBusyId(null);
    }
  }

  async function handleDelete(node: Node) {
    setBusyId(node.id);
    try {
      await api.deleteNode(node.id);
      toast.success(`Deleted node ${node.name}`);
      await onRefresh(true);
    } catch (err) {
      toast.error('Failed to delete node', { description: errorMessage(err) });
    } finally {
      setBusyId(null);
    }
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">Nodes</h1>
          <p className="text-sm text-muted-foreground">
            Compute worker nodes, runtime capabilities, resource utilization, and enrollment tokens.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => {
              void onRefresh(false);
              void loadTokens();
            }}
          >
            <RefreshCw className="mr-1.5 h-3.5 w-3.5" />
            Refresh
          </Button>
          <Button type="button" size="sm" onClick={() => setTokenOpen(true)}>
            <KeyRound className="mr-1.5 h-3.5 w-3.5" />
            Generate Join Token
          </Button>
        </div>
      </div>

      {loading && nodes.length === 0 ? (
        <div className="grid gap-4 md:grid-cols-2">
          <Skeleton className="h-56 w-full" />
          <Skeleton className="h-56 w-full" />
        </div>
      ) : nodes.length === 0 ? (
        <Card>
          <EmptyState
            icon={Cpu}
            title="No nodes registered"
            description="Generate a join token and start compute-worker on a Linux host to join this cluster."
            action={
              <Button type="button" size="sm" onClick={() => setTokenOpen(true)}>
                <KeyRound className="mr-1.5 h-3.5 w-3.5" />
                Generate Join Token
              </Button>
            }
          />
        </Card>
      ) : (
        <div className="grid gap-4 md:grid-cols-2">
          {nodes.map((node) => {
            const isBusy = busyId === node.id;
            const runtimes = node.status.runtimes ?? [];
            const taints = node.spec.taints ?? [];

            return (
              <Card key={node.id} className="p-5 space-y-4">
                <div className="flex items-start justify-between gap-3">
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="font-semibold text-sm">{node.name}</span>
                      <StatusBadge status={node.status.phase} />
                      {node.spec.unschedulable ? (
                        <StatusBadge status="Cordoned" />
                      ) : null}
                    </div>
                    <div className="mt-1 font-mono text-[11px] text-muted-foreground">
                      {node.id} · {node.status.arch || 'unknown'}/{node.status.os || 'linux'}
                      {node.status.ip_address ? ` · ${node.status.ip_address}` : ''}
                    </div>
                  </div>
                  <div className="flex items-center gap-1">
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="h-7 px-2 text-xs"
                      disabled={isBusy}
                      onClick={() => void toggleCordon(node)}
                    >
                      {node.spec.unschedulable ? (
                        <>
                          <CheckCircle2 className="mr-1 h-3 w-3" />
                          Uncordon
                        </>
                      ) : (
                        <>
                          <Ban className="mr-1 h-3 w-3" />
                          Cordon
                        </>
                      )}
                    </Button>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      className="h-7 w-7 text-muted-foreground hover:text-destructive"
                      disabled={isBusy}
                      aria-label={`Delete node ${node.name}`}
                      onClick={() => void handleDelete(node)}
                    >
                      <Trash2 className="h-3.5 w-3.5" />
                    </Button>
                  </div>
                </div>

                <div className="space-y-2.5">
                  <ResourceBar
                    label="CPU"
                    allocated={node.status.allocated.milli_vcpu}
                    actual={node.status.actual_usage.milli_vcpu}
                    allocatable={node.status.allocatable.milli_vcpu}
                    format={formatMilliVCPU}
                  />
                  <ResourceBar
                    label="Memory"
                    allocated={node.status.allocated.memory_mb}
                    actual={node.status.actual_usage.memory_mb}
                    allocatable={node.status.allocatable.memory_mb}
                    format={formatMemory}
                  />
                  <ResourceBar
                    label="Disk"
                    allocated={node.status.allocated.disk_mb}
                    actual={node.status.actual_usage.disk_mb}
                    allocatable={node.status.allocatable.disk_mb}
                    format={formatDiskMB}
                  />
                </div>

                <div className="flex flex-wrap items-center gap-1.5 pt-1">
                  {runtimes.length > 0 ? (
                    runtimes.map((rc) => (
                      <div key={rc.name} className="inline-flex items-center gap-1">
                        <RuntimeBadge
                          runtime={rc.name}
                          className={rc.available ? '' : 'opacity-40 line-through'}
                        />
                      </div>
                    ))
                  ) : (
                    <span className="text-xs text-muted-foreground">No runtimes reported</span>
                  )}
                </div>

                {taints.length > 0 ? (
                  <div className="flex flex-wrap items-center gap-1.5 border-t border-border pt-3">
                    <span className="text-[11px] text-muted-foreground mr-1">Taints:</span>
                    {taints.map((t, idx) => (
                      <Badge key={idx} variant="outline" className="font-mono text-[10px]">
                        {t.key}
                        {t.value ? `=${t.value}` : ''}:{t.effect}
                      </Badge>
                    ))}
                  </div>
                ) : null}
              </Card>
            );
          })}
        </div>
      )}

      {tokens.length > 0 ? (
        <Card className="p-4 space-y-3">
          <div className="text-sm font-medium">Join Tokens</div>
          <div className="divide-y divide-border">
            {tokens.map((t) => (
              <div
                key={t.id}
                className="flex items-center justify-between gap-3 py-2 text-xs"
              >
                <div>
                  <div className="font-medium">{t.name}</div>
                  <div className="font-mono text-[11px] text-muted-foreground">
                    {t.id}
                    {t.pool_id ? ` · pool: ${t.pool_id}` : ''} · expires{' '}
                    {formatDateTime(t.expires_at)}
                    {t.used_by_node_id ? ` · used by ${t.used_by_node_id}` : ''}
                  </div>
                </div>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="h-7 w-7 text-muted-foreground hover:text-destructive"
                  aria-label={`Delete token ${t.name}`}
                  onClick={() => {
                    void api
                      .deleteNodeToken(t.id)
                      .then(() => {
                        toast.success('Token revoked');
                        void loadTokens();
                      })
                      .catch((err) =>
                        toast.error('Failed to revoke token', {
                          description: errorMessage(err),
                        }),
                      );
                  }}
                >
                  <Trash2 className="h-3.5 w-3.5" />
                </Button>
              </div>
            ))}
          </div>
        </Card>
      ) : null}

      <GenerateJoinTokenDialog
        open={tokenOpen}
        onOpenChange={setTokenOpen}
        onCreated={() => void loadTokens()}
      />
    </div>
  );
}

function GenerateJoinTokenDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: () => void;
}) {
  const [name, setName] = useState('worker-join');
  const [poolId, setPoolId] = useState('');
  const [ttlHours, setTtlHours] = useState('24');
  const [submitting, setSubmitting] = useState(false);
  const [result, setResult] = useState<CreateNodeTokenResponse | null>(null);

  const serverOrigin =
    typeof window !== 'undefined' ? window.location.origin : 'https://localhost:8080';
  const freshHostJoinCommand = result
    ? `curl -fsSL ${serverOrigin}/api/v1/join/install.sh | sudo COMPUTE_NODE_TOKEN=${result.secret} bash -s -- --role worker --server ${serverOrigin}`
    : '';
  const kubeadmJoinCommand = result
    ? `sudo compute cluster join ${serverOrigin} --token ${result.secret}`
    : '';
  const wsOrigin = serverOrigin.replace(/^http/, 'ws');
  const joinCommand = result
    ? `compute-worker --server ${wsOrigin}/api/v1/nodelink --token ${result.secret}`
    : '';

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    setSubmitting(true);
    try {
      const res = await api.createNodeToken({
        name: name.trim() || 'worker-join',
        pool_id: poolId.trim() || undefined,
        ttl_seconds: Math.max(60, Math.round((Number(ttlHours) || 24) * 3600)),
        single_use: true,
      });
      setResult(res);
      toast.success('Join token generated');
      onCreated();
    } catch (err) {
      toast.error('Failed to generate join token', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next) setResult(null);
        onOpenChange(next);
      }}
    >
      <DialogContent className="sm:max-w-xl">
        <DialogHeader>
          <DialogTitle>Generate Join Token</DialogTitle>
          <DialogDescription>
            Run the generated command on a Linux host to enroll it as a compute-worker node.
          </DialogDescription>
        </DialogHeader>

        {result ? (
          <div className="space-y-3 min-w-0">
            <div className="space-y-1.5">
              <Label>Fresh Linux host (installs worker dependencies &amp; joins)</Label>
              <div className="flex min-w-0 items-start gap-2 rounded-md border border-primary/30 bg-primary/5 p-3">
                <code className="min-w-0 flex-1 overflow-x-auto whitespace-pre pb-1 font-mono text-xs">
                  {freshHostJoinCommand}
                </code>
                <CopyButton value={freshHostJoinCommand} className="shrink-0" />
              </div>
            </div>
            <div className="space-y-1.5">
              <Label>Quick join (Compute CLI already installed)</Label>
              <div className="flex min-w-0 items-start gap-2 rounded-md border border-border bg-muted/50 p-3">
                <code className="min-w-0 flex-1 overflow-x-auto whitespace-pre pb-1 font-mono text-xs">
                  {kubeadmJoinCommand}
                </code>
                <CopyButton value={kubeadmJoinCommand} className="shrink-0" />
              </div>
            </div>
            <div className="space-y-1.5">
              <Label>Standalone worker</Label>
              <div className="flex min-w-0 items-start gap-2 rounded-md border border-border bg-muted/50 p-3">
                <code className="min-w-0 flex-1 overflow-x-auto whitespace-pre pb-1 font-mono text-xs">
                  {joinCommand}
                </code>
                <CopyButton value={joinCommand} className="shrink-0" />
              </div>
            </div>
            <p className="text-xs text-muted-foreground">
              Save this token now — the secret is only displayed once.
            </p>
            <DialogFooter>
              <Button
                type="button"
                onClick={() => {
                  setResult(null);
                  onOpenChange(false);
                }}
              >
                Done
              </Button>
            </DialogFooter>
          </div>
        ) : (
          <form onSubmit={handleSubmit} className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="tok-name">Token Name</Label>
              <Input
                id="tok-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                required
              />
            </div>
            <div className="grid grid-cols-2 gap-3">
              <div className="space-y-1.5">
                <Label htmlFor="tok-pool">Pool ID (optional)</Label>
                <Input
                  id="tok-pool"
                  placeholder="default"
                  value={poolId}
                  onChange={(e) => setPoolId(e.target.value)}
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="tok-ttl">TTL (hours)</Label>
                <Input
                  id="tok-ttl"
                  type="number"
                  min="1"
                  value={ttlHours}
                  onChange={(e) => setTtlHours(e.target.value)}
                />
              </div>
            </div>
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                onClick={() => onOpenChange(false)}
              >
                Cancel
              </Button>
              <Button type="submit" disabled={submitting}>
                {submitting && <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />}
                Generate
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  );
}
