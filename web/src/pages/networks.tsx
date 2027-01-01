import { useEffect, useState, type FormEvent } from 'react';
import { Loader2, Network as NetworkIcon, Plus, RefreshCw, Trash2 } from 'lucide-react';
import { toast } from 'sonner';

import { Badge } from '@/components/ui/badge';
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
import { StatusBadge } from '@/components/status-badge';
import { api, errorMessage } from '@/lib/api';
import type { Network, NetworkEndpoint, NetworkMode } from '@/lib/types';

export function NetworksPage({
  networks,
  loading,
  onRefresh,
}: {
  networks: Network[];
  loading: boolean;
  onRefresh: (silent?: boolean) => Promise<void>;
}) {
  const [createOpen, setCreateOpen] = useState(false);
  const [selectedNet, setSelectedNet] = useState<Network | null>(null);
  const [endpoints, setEndpoints] = useState<NetworkEndpoint[]>([]);
  const [loadingEndpoints, setLoadingEndpoints] = useState(false);

  useEffect(() => {
    if (!selectedNet) {
      if (networks.length > 0) setSelectedNet(networks[0]);
      return;
    }
    const stillExists = networks.find((n) => n.id === selectedNet.id);
    if (!stillExists) {
      setSelectedNet(networks[0] ?? null);
    }
  }, [networks, selectedNet]);

  useEffect(() => {
    if (!selectedNet) {
      setEndpoints([]);
      return;
    }
    let cancelled = false;
    setLoadingEndpoints(true);
    void api
      .listNetworkEndpoints(selectedNet.id)
      .then((res) => {
        if (!cancelled) setEndpoints(res.items ?? []);
      })
      .catch(() => {
        if (!cancelled) setEndpoints([]);
      })
      .finally(() => {
        if (!cancelled) setLoadingEndpoints(false);
      });
    return () => {
      cancelled = true;
    };
  }, [selectedNet?.id]);

  async function handleDelete(net: Network) {
    try {
      await api.deleteNetwork(net.id);
      toast.success(`Deleted network ${net.name}`);
      await onRefresh(true);
    } catch (err) {
      toast.error('Failed to delete network', { description: errorMessage(err) });
    }
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">Networks</h1>
          <p className="text-sm text-muted-foreground">
            Declarative L2/L3 subnets, VNI overlay topology, egress policies, and endpoints.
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
            Create Network
          </Button>
        </div>
      </div>

      <Card className="overflow-hidden">
        {loading && networks.length === 0 ? (
          <div className="p-4 space-y-2">
            <Skeleton className="h-9 w-full" />
            <Skeleton className="h-9 w-full" />
          </div>
        ) : networks.length === 0 ? (
          <EmptyState
            icon={NetworkIcon}
            title="No networks yet"
            description="Create a virtual subnet to isolate or connect sandboxes across nodes."
            action={
              <Button type="button" size="sm" onClick={() => setCreateOpen(true)}>
                <Plus className="mr-1.5 h-3.5 w-3.5" />
                Create Network
              </Button>
            }
          />
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Name</TableHead>
                <TableHead>CIDR</TableHead>
                <TableHead>VNI</TableHead>
                <TableHead>Mode</TableHead>
                <TableHead>IPs</TableHead>
                <TableHead>Peers</TableHead>
                <TableHead>Egress Policy</TableHead>
                <TableHead>Phase</TableHead>
                <TableHead className="text-right">Actions</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {networks.map((net) => {
                const selected = selectedNet?.id === net.id;
                return (
                  <TableRow
                    key={net.id}
                    className={selected ? 'bg-muted/50 cursor-pointer' : 'cursor-pointer'}
                    onClick={() => setSelectedNet(net)}
                  >
                    <TableCell>
                      <div className="font-medium text-sm">{net.name}</div>
                      <div className="font-mono text-[11px] text-muted-foreground">
                        {net.id}
                      </div>
                    </TableCell>
                    <TableCell className="font-mono text-xs">{net.spec.cidr}</TableCell>
                    <TableCell className="font-mono text-xs tabular">
                      {net.spec.vni}
                    </TableCell>
                    <TableCell className="text-xs">{net.spec.mode}</TableCell>
                    <TableCell className="font-mono text-xs tabular">
                      {net.status.allocated_ips}
                    </TableCell>
                    <TableCell className="font-mono text-xs tabular">
                      {net.status.peer_count}
                    </TableCell>
                    <TableCell>
                      <div className="flex flex-wrap gap-1">
                        {net.spec.egress_policy?.allow_internet ? (
                          <Badge variant="outline" className="text-[10px]">
                            internet
                          </Badge>
                        ) : null}
                        {net.spec.egress_policy?.allow_lan ? (
                          <Badge variant="outline" className="text-[10px]">
                            lan
                          </Badge>
                        ) : null}
                        {net.spec.egress_policy?.allow_imds ? (
                          <Badge variant="outline" className="text-[10px]">
                            imds
                          </Badge>
                        ) : null}
                        {!net.spec.egress_policy?.allow_internet &&
                        !net.spec.egress_policy?.allow_lan &&
                        !net.spec.egress_policy?.allow_imds ? (
                          <span className="text-xs text-muted-foreground">deny-all</span>
                        ) : null}
                      </div>
                    </TableCell>
                    <TableCell>
                      <StatusBadge status={net.status.phase} />
                    </TableCell>
                    <TableCell className="text-right">
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon"
                        className="h-7 w-7 text-muted-foreground hover:text-destructive"
                        aria-label={`Delete network ${net.name}`}
                        onClick={(e) => {
                          e.stopPropagation();
                          void handleDelete(net);
                        }}
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                      </Button>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
      </Card>

      {selectedNet ? (
        <Card className="overflow-hidden">
          <div className="flex items-center justify-between border-b border-border px-4 py-3">
            <div>
              <h2 className="text-sm font-medium">
                Endpoints — <span className="font-mono">{selectedNet.name}</span>
              </h2>
              <p className="text-xs text-muted-foreground">
                Active sandbox network attachments in {selectedNet.spec.cidr}.
              </p>
            </div>
          </div>
          {loadingEndpoints ? (
            <div className="p-4">
              <Skeleton className="h-8 w-full" />
            </div>
          ) : endpoints.length === 0 ? (
            <div className="p-6 text-center text-xs text-muted-foreground">
              No endpoints attached to this network.
            </div>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Sandbox ID</TableHead>
                  <TableHead>Node ID</TableHead>
                  <TableHead>IP</TableHead>
                  <TableHead>MAC</TableHead>
                  <TableHead>Host Interface</TableHead>
                  <TableHead>Phase</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {endpoints.map((ep) => (
                  <TableRow key={ep.id}>
                    <TableCell className="font-mono text-xs">{ep.spec.sandbox_id}</TableCell>
                    <TableCell className="font-mono text-xs">{ep.spec.node_id}</TableCell>
                    <TableCell className="font-mono text-xs">{ep.spec.ip}</TableCell>
                    <TableCell className="font-mono text-xs">{ep.spec.mac}</TableCell>
                    <TableCell className="font-mono text-xs">
                      {ep.status.host_interface || '—'}
                    </TableCell>
                    <TableCell>
                      <StatusBadge status={ep.status.phase} />
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </Card>
      ) : null}

      <CreateNetworkDialog
        open={createOpen}
        onOpenChange={setCreateOpen}
        onCreated={() => void onRefresh(true)}
      />
    </div>
  );
}

function CreateNetworkDialog({
  open,
  onOpenChange,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  onCreated: () => void;
}) {
  const [name, setName] = useState('');
  const [cidr, setCidr] = useState('10.200.0.0/24');
  const [vni, setVni] = useState('100');
  const [mode, setMode] = useState<NetworkMode>('Isolated');
  const [allowInternet, setAllowInternet] = useState(true);
  const [allowLan, setAllowLan] = useState(false);
  const [allowImds, setAllowImds] = useState(false);
  const [submitting, setSubmitting] = useState(false);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!name.trim() || !cidr.trim()) {
      toast.error('Name and CIDR are required');
      return;
    }
    setSubmitting(true);
    try {
      await api.createNetwork({
        name: name.trim(),
        spec: {
          cidr: cidr.trim(),
          vni: Math.max(0, Math.round(Number(vni) || 0)),
          mode,
          egress_policy: {
            allow_internet: allowInternet,
            allow_lan: allowLan,
            allow_imds: allowImds,
          },
        },
      });
      toast.success(`Network ${name.trim()} created`);
      setName('');
      onOpenChange(false);
      onCreated();
    } catch (err) {
      toast.error('Failed to create network', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Create Network</DialogTitle>
          <DialogDescription>
            Define a declarative subnet with explicit isolation and egress controls.
          </DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="net-name">Name</Label>
            <Input
              id="net-name"
              placeholder="app-net"
              value={name}
              onChange={(e) => setName(e.target.value)}
              required
            />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="net-cidr">CIDR</Label>
              <Input
                id="net-cidr"
                value={cidr}
                onChange={(e) => setCidr(e.target.value)}
                required
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="net-vni">VNI</Label>
              <Input
                id="net-vni"
                type="number"
                min="0"
                value={vni}
                onChange={(e) => setVni(e.target.value)}
              />
            </div>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="net-mode">Mode</Label>
            <Select value={mode} onValueChange={(v) => setMode(v as NetworkMode)}>
              <SelectTrigger id="net-mode">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="Isolated">Isolated</SelectItem>
                <SelectItem value="Shared">Shared</SelectItem>
                <SelectItem value="Overlay">Overlay</SelectItem>
              </SelectContent>
            </Select>
          </div>
          <div className="space-y-2">
            <Label>Egress Policy</Label>
            <div className="flex flex-col gap-2 text-sm">
              <label className="flex items-center gap-2">
                <Checkbox
                  checked={allowInternet}
                  onCheckedChange={(v) => setAllowInternet(v === true)}
                />
                Allow Internet egress
              </label>
              <label className="flex items-center gap-2">
                <Checkbox
                  checked={allowLan}
                  onCheckedChange={(v) => setAllowLan(v === true)}
                />
                Allow LAN egress
              </label>
              <label className="flex items-center gap-2">
                <Checkbox
                  checked={allowImds}
                  onCheckedChange={(v) => setAllowImds(v === true)}
                />
                Allow IMDS egress
              </label>
            </div>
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
