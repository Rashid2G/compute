import { useEffect, useState, type FormEvent } from 'react';
import { KeyRound, Loader2, Plus, RefreshCw, Shield, Trash2 } from 'lucide-react';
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
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table';
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs';
import { CopyButton } from '@/components/copy-button';
import { EmptyState } from '@/components/empty-state';
import { StatusBadge } from '@/components/status-badge';
import { api, errorMessage } from '@/lib/api';
import { formatDateTime } from '@/lib/format';
import type { APIKey, AuditEvent } from '@/lib/types';

export function AccessPage() {
  const [keys, setKeys] = useState<APIKey[]>([]);
  const [events, setEvents] = useState<AuditEvent[]>([]);
  const [createOpen, setCreateOpen] = useState(false);
  const [createdSecret, setCreatedSecret] = useState<string | null>(null);

  const loadAll = async () => {
    try {
      const [k, e] = await Promise.all([api.listAPIKeys(), api.listAuditEvents(100)]);
      setKeys(k.items ?? []);
      setEvents(e.items ?? []);
    } catch (err) {
      toast.error('Failed to load access data', { description: errorMessage(err) });
    }
  };

  useEffect(() => {
    void loadAll();
  }, []);

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-xl font-semibold tracking-tight">Access &amp; Audit</h1>
          <p className="text-sm text-muted-foreground">
            Manage API keys for automation and inspect control-plane audit events.
          </p>
        </div>
        <div className="flex items-center gap-2">
          <Button type="button" variant="outline" size="sm" onClick={() => void loadAll()}>
            <RefreshCw className="mr-1.5 h-3.5 w-3.5" />
            Refresh
          </Button>
          <Button type="button" size="sm" onClick={() => setCreateOpen(true)}>
            <Plus className="mr-1.5 h-3.5 w-3.5" />
            Create API Key
          </Button>
        </div>
      </div>

      <Tabs defaultValue="keys" className="space-y-4">
        <TabsList>
          <TabsTrigger value="keys">API Keys ({keys.length})</TabsTrigger>
          <TabsTrigger value="audit">Audit Events ({events.length})</TabsTrigger>
        </TabsList>

        <TabsContent value="keys">
          <Card className="overflow-hidden">
            {keys.length === 0 ? (
              <EmptyState
                icon={KeyRound}
                title="No API keys"
                description="Mint a scoped API key for CLI or CI access."
              />
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Name</TableHead>
                    <TableHead>Prefix</TableHead>
                    <TableHead>Created</TableHead>
                    <TableHead>Expires</TableHead>
                    <TableHead className="text-right">Actions</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {keys.map((k) => (
                    <TableRow key={k.id}>
                      <TableCell className="font-medium text-sm">{k.name}</TableCell>
                      <TableCell className="font-mono text-xs">{k.prefix}…</TableCell>
                      <TableCell className="text-xs text-muted-foreground">
                        {formatDateTime(k.created_at)}
                      </TableCell>
                      <TableCell className="text-xs text-muted-foreground">
                        {formatDateTime(k.expires_at)}
                      </TableCell>
                      <TableCell className="text-right">
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon"
                          className="h-7 w-7 text-muted-foreground hover:text-destructive"
                          aria-label={`Delete API key ${k.name}`}
                          onClick={() => {
                            void api
                              .deleteAPIKey(k.id)
                              .then(() => {
                                toast.success('API key revoked');
                                void loadAll();
                              })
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

        <TabsContent value="audit">
          <Card className="overflow-hidden">
            {events.length === 0 ? (
              <EmptyState
                icon={Shield}
                title="No audit events"
                description="Mutating control-plane requests will appear here."
              />
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Time</TableHead>
                    <TableHead>Action</TableHead>
                    <TableHead>Resource</TableHead>
                    <TableHead>Actor</TableHead>
                    <TableHead>Result</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {events.map((ev) => (
                    <TableRow key={ev.id}>
                      <TableCell className="text-xs text-muted-foreground whitespace-nowrap">
                        {formatDateTime(ev.created_at)}
                      </TableCell>
                      <TableCell className="font-mono text-xs">{ev.action}</TableCell>
                      <TableCell className="font-mono text-xs">
                        {ev.resource_kind}/{ev.resource_id}
                      </TableCell>
                      <TableCell className="font-mono text-xs text-muted-foreground">
                        {ev.actor_id}
                      </TableCell>
                      <TableCell>
                        <StatusBadge status={ev.result === 'ok' ? 'Succeeded' : ev.result} />
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </Card>
        </TabsContent>
      </Tabs>

      <CreateAPIKeyDialog
        open={createOpen}
        onOpenChange={(open) => {
          if (!open) setCreatedSecret(null);
          setCreateOpen(open);
        }}
        secret={createdSecret}
        onSecret={setCreatedSecret}
        onCreated={() => void loadAll()}
      />
    </div>
  );
}

function CreateAPIKeyDialog({
  open,
  onOpenChange,
  secret,
  onSecret,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  secret: string | null;
  onSecret: (s: string | null) => void;
  onCreated: () => void;
}) {
  const [name, setName] = useState('');
  const [submitting, setSubmitting] = useState(false);

  async function handleSubmit(e: FormEvent) {
    e.preventDefault();
    if (!name.trim()) return;
    setSubmitting(true);
    try {
      const res = await api.createAPIKey({ name: name.trim() });
      onSecret(res.secret);
      setName('');
      onCreated();
    } catch (err) {
      toast.error('Failed to create API key', { description: errorMessage(err) });
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Create API Key</DialogTitle>
          <DialogDescription>
            Generate a programmatic bearer token scoped to your tenant.
          </DialogDescription>
        </DialogHeader>
        {secret ? (
          <div className="space-y-3">
            <div className="flex items-start gap-2 rounded-md border border-border bg-muted/50 p-3">
              <code className="flex-1 break-all font-mono text-xs">{secret}</code>
              <CopyButton value={secret} />
            </div>
            <p className="text-xs text-muted-foreground">
              Copy this secret now — it will not be shown again.
            </p>
            <DialogFooter>
              <Button type="button" onClick={() => onOpenChange(false)}>
                Done
              </Button>
            </DialogFooter>
          </div>
        ) : (
          <form onSubmit={handleSubmit} className="space-y-4">
            <div className="space-y-1.5">
              <Label htmlFor="key-name">Key Name</Label>
              <Input
                id="key-name"
                placeholder="ci-deploy"
                value={name}
                onChange={(e) => setName(e.target.value)}
                required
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
        )}
      </DialogContent>
    </Dialog>
  );
}
