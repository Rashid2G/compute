import { useState, type FormEvent } from 'react';
import { Globe, Loader2, Plus, RefreshCw, Trash2 } from 'lucide-react';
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
import type { IngressRoute, PortForward, Sandbox } from '@/lib/types';

export function IngressPage({
  ingressRoutes,
  portForwards,
  sandboxes,
  onRefresh,
}: {
  ingressRoutes: IngressRoute[];
  portForwards: PortForward[];
  sandboxes: Sandbox[];
  onRefresh: (silent?: boolean) => Promise<void>;
}) {
  const [routeOpen, setRouteOpen] = useState(false);
  const [pfOpen, setPfOpen] = useState(false);

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">Ingress &amp; Port Forwards</h1>
          <p className="text-sm text-muted-foreground">
            Expose HTTP/HTTPS routes and L4 TCP/UDP port forwards to sandboxes.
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
          <Button type="button" variant="outline" size="sm" onClick={() => setPfOpen(true)}>
            <Plus className="mr-1.5 h-3.5 w-3.5" />
            Port Forward
          </Button>
          <Button type="button" size="sm" onClick={() => setRouteOpen(true)}>
            <Plus className="mr-1.5 h-3.5 w-3.5" />
            Ingress Route
          </Button>
        </div>
      </div>

      <Tabs defaultValue="routes" className="space-y-4">
        <TabsList>
          <TabsTrigger value="routes">Routes ({ingressRoutes.length})</TabsTrigger>
          <TabsTrigger value="forwards">Port Forwards ({portForwards.length})</TabsTrigger>
        </TabsList>

        <TabsContent value="routes">
          <Card className="overflow-hidden">
            {ingressRoutes.length === 0 ? (
              <EmptyState
                icon={Globe}
                title="No ingress routes"
                description="Create an HTTP/HTTPS route to publish a sandbox port."
              />
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Name</TableHead>
                    <TableHead>Hostname</TableHead>
                    <TableHead>Sandbox</TableHead>
                    <TableHead>Port</TableHead>
                    <TableHead>Phase</TableHead>
                    <TableHead className="text-right">Actions</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {ingressRoutes.map((r) => (
                    <TableRow key={r.id}>
                      <TableCell className="font-medium text-sm">{r.name}</TableCell>
                      <TableCell className="font-mono text-xs">
                        {r.spec.hostname}
                        {r.spec.path_prefix || ''}
                      </TableCell>
                      <TableCell className="font-mono text-xs">{r.spec.sandbox_id}</TableCell>
                      <TableCell className="font-mono text-xs tabular">
                        {r.spec.target_port}
                      </TableCell>
                      <TableCell>
                        <StatusBadge status={r.status.phase} />
                      </TableCell>
                      <TableCell className="text-right">
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          className="h-7 w-7 text-muted-foreground hover:text-destructive"
                          aria-label={`Delete ingress ${r.name}`}
                          onClick={() => {
                            void api
                              .deleteIngressRoute(r.id)
                              .then(() => onRefresh(true))
                              .catch((err) =>
                                toast.error('Delete failed', { description: errorMessage(err) }),
                              );
                          }}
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

        <TabsContent value="forwards">
          <Card className="overflow-hidden">
            {portForwards.length === 0 ? (
              <EmptyState
                icon={Globe}
                title="No port forwards"
                description="Forward a host TCP/UDP port into a sandbox."
              />
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Name</TableHead>
                    <TableHead>Protocol</TableHead>
                    <TableHead>Ports</TableHead>
                    <TableHead>Sandbox</TableHead>
                    <TableHead>Phase</TableHead>
                    <TableHead className="text-right">Actions</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {portForwards.map((pf) => (
                    <TableRow key={pf.id}>
                      <TableCell className="font-medium text-sm">{pf.name}</TableCell>
                      <TableCell className="font-mono text-xs uppercase">
                        {pf.spec.protocol}
                      </TableCell>
                      <TableCell className="font-mono text-xs tabular">
                        {pf.spec.listen_port} → {pf.spec.target_port}
                      </TableCell>
                      <TableCell className="font-mono text-xs">{pf.spec.sandbox_id}</TableCell>
                      <TableCell>
                        <StatusBadge status={pf.status.phase} />
                      </TableCell>
                      <TableCell className="text-right">
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          className="h-7 w-7 text-muted-foreground hover:text-destructive"
                          aria-label={`Delete port forward ${pf.name}`}
                          onClick={() => {
                            void api
                              .deletePortForward(pf.id)
                              .then(() => onRefresh(true))
                              .catch((err) =>
                                toast.error('Delete failed', { description: errorMessage(err) }),
                              );
                          }}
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

      <CreateIngressDialog
        open={routeOpen}
        onOpenChange={setRouteOpen}
        sandboxes={sandboxes}
        onCreated={() => void onRefresh(true)}
      />
      <CreatePortForwardDialog
        open={pfOpen}
        onOpenChange={setPfOpen}
        sandboxes={sandboxes}
        onCreated={() => void onRefresh(true)}
      />
    </div>
  );
}

function CreateIngressDialog({
  open,
  onOpenChange,
  sandboxes,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  sandboxes: Sandbox[];
  onCreated: () => void;
}) {
  const [name, setName] = useState('');
  const [hostname, setHostname] = useState('');
  const [sandboxId, setSandboxId] = useState('');
  const [targetPort, setTargetPort] = useState('8080');
  const [submitting, setSubmitting] = useState(false);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!name.trim() || !hostname.trim() || !sandboxId) return;
    setSubmitting(true);
    try {
      await api.createIngressRoute({
        name: name.trim(),
        spec: {
          sandbox_id: sandboxId,
          hostname: hostname.trim(),
          target_port: Math.max(1, Math.round(Number(targetPort) || 8080)),
        },
      });
      toast.success('Ingress route created');
      setName('');
      setHostname('');
      onOpenChange(false);
      onCreated();
    } catch (err) {
      toast.error('Failed to create route', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Create Ingress Route</DialogTitle>
          <DialogDescription>Route an HTTP hostname to a sandbox port.</DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="ing-name">Name</Label>
            <Input id="ing-name" value={name} onChange={(e) => setName(e.target.value)} required />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="ing-host">Hostname</Label>
            <Input
              id="ing-host"
              placeholder="app.example.local"
              value={hostname}
              onChange={(e) => setHostname(e.target.value)}
              required
            />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="ing-sbx">Sandbox</Label>
              <Select value={sandboxId} onValueChange={setSandboxId}>
                <SelectTrigger id="ing-sbx">
                  <SelectValue placeholder="Select sandbox" />
                </SelectTrigger>
                <SelectContent>
                  {sandboxes.map((s) => (
                    <SelectItem key={s.id} value={s.id}>
                      {s.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="ing-port">Target Port</Label>
              <Input
                id="ing-port"
                type="number"
                value={targetPort}
                onChange={(e) => setTargetPort(e.target.value)}
                required
              />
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

function CreatePortForwardDialog({
  open,
  onOpenChange,
  sandboxes,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  sandboxes: Sandbox[];
  onCreated: () => void;
}) {
  const [name, setName] = useState('');
  const [sandboxId, setSandboxId] = useState('');
  const [protocol, setProtocol] = useState('tcp');
  const [listenPort, setListenPort] = useState('18081');
  const [targetPort, setTargetPort] = useState('8080');
  const [submitting, setSubmitting] = useState(false);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!name.trim() || !sandboxId) return;
    setSubmitting(true);
    try {
      await api.createPortForward({
        name: name.trim(),
        spec: {
          sandbox_id: sandboxId,
          protocol,
          listen_port: Math.max(1, Math.round(Number(listenPort) || 18081)),
          target_port: Math.max(1, Math.round(Number(targetPort) || 8080)),
        },
      });
      toast.success('Port forward created');
      setName('');
      onOpenChange(false);
      onCreated();
    } catch (err) {
      toast.error('Failed to create port forward', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Create Port Forward</DialogTitle>
          <DialogDescription>Forward a host port into a sandbox.</DialogDescription>
        </DialogHeader>
        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="pf-name">Name</Label>
            <Input id="pf-name" value={name} onChange={(e) => setName(e.target.value)} required />
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="pf-sbx">Sandbox</Label>
              <Select value={sandboxId} onValueChange={setSandboxId}>
                <SelectTrigger id="pf-sbx">
                  <SelectValue placeholder="Select sandbox" />
                </SelectTrigger>
                <SelectContent>
                  {sandboxes.map((s) => (
                    <SelectItem key={s.id} value={s.id}>
                      {s.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="pf-proto">Protocol</Label>
              <Select value={protocol} onValueChange={setProtocol}>
                <SelectTrigger id="pf-proto">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="tcp">TCP</SelectItem>
                  <SelectItem value="udp">UDP</SelectItem>
                </SelectContent>
              </Select>
            </div>
          </div>
          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <Label htmlFor="pf-listen">Listen Port</Label>
              <Input
                id="pf-listen"
                type="number"
                value={listenPort}
                onChange={(e) => setListenPort(e.target.value)}
                required
              />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="pf-target">Target Port</Label>
              <Input
                id="pf-target"
                type="number"
                value={targetPort}
                onChange={(e) => setTargetPort(e.target.value)}
                required
              />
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
