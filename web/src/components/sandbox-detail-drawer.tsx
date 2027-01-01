import { useEffect, useState, type FormEvent } from 'react';
import {
  CheckCircle2,
  Circle,
  Loader2,
  Moon,
  Pause,
  Play,
  Square,
  Terminal,
  Trash2,
  XCircle,
} from 'lucide-react';
import { toast } from 'sonner';

import { Badge } from '@/components/ui/badge';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Label } from '@/components/ui/label';
import { Separator } from '@/components/ui/separator';
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from '@/components/ui/sheet';
import { CopyButton } from '@/components/copy-button';
import { RuntimeBadge, StatusBadge } from '@/components/status-badge';
import { api, errorMessage } from '@/lib/api';
import { formatDateTime } from '@/lib/format';
import type { Condition, ExecResponse, Sandbox } from '@/lib/types';

const STANDARD_CONDITIONS = [
  'Scheduled',
  'ArtifactReady',
  'StorageReady',
  'NetworkReady',
  'RuntimeReady',
  'GuestAgentReady',
] as const;

function decodeBase64Output(value?: string): string {
  if (!value) return '';
  try {
    const binary = window.atob(value);
    const bytes = new Uint8Array(binary.length);
    for (let i = 0; i < binary.length; i += 1) {
      bytes[i] = binary.charCodeAt(i);
    }
    return new TextDecoder().decode(bytes);
  } catch {
    return value;
  }
}

function conditionIcon(status?: string) {
  const s = (status || '').toLowerCase();
  if (s === 'true') {
    return <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-emerald-500" />;
  }
  if (s === 'false') {
    return <XCircle className="h-3.5 w-3.5 shrink-0 text-destructive" />;
  }
  return <Circle className="h-3.5 w-3.5 shrink-0 text-muted-foreground" />;
}

function conditionBadgeClass(status?: string): string {
  const s = (status || '').toLowerCase();
  if (s === 'true') {
    return 'border-emerald-500/25 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400';
  }
  if (s === 'false') {
    return 'border-destructive/25 bg-destructive/10 text-destructive';
  }
  return 'border-border bg-secondary text-muted-foreground';
}

export function SandboxDetailDrawer({
  sandbox,
  open,
  busy,
  onOpenChange,
  onOpenConsole,
  onAction,
  onDelete,
}: {
  sandbox: Sandbox | null;
  open: boolean;
  busy: boolean;
  onOpenChange: (open: boolean) => void;
  onOpenConsole: (sbx: Sandbox) => void;
  onAction: (sbx: Sandbox, label: string, fn: () => Promise<unknown>) => void;
  onDelete: (sbx: Sandbox) => void;
}) {
  const [command, setCommand] = useState('');
  const [execUser, setExecUser] = useState('');
  const [execLoading, setExecLoading] = useState(false);
  const [execResult, setExecResult] = useState<ExecResponse | null>(null);
  const [execError, setExecError] = useState<string | null>(null);

  useEffect(() => {
    setExecResult(null);
    setExecError(null);
  }, [sandbox?.id]);

  if (!sandbox) {
    return (
      <Sheet open={open} onOpenChange={onOpenChange}>
        <SheetContent side="right" className="w-full sm:max-w-xl" />
      </Sheet>
    );
  }

  const phase = (sandbox.status.phase || '').toLowerCase();
  const isRunning = phase === 'running';
  const isSuspended =
    phase === 'suspended' || phase === 'paused' || phase === 'hibernated';
  const isBound = Boolean(sandbox.binding?.node_id);

  const conditionMap = new Map<string, Condition>();
  for (const cond of sandbox.status.conditions ?? []) {
    conditionMap.set(cond.type.toLowerCase(), cond);
  }
  const extraConditions = (sandbox.status.conditions ?? []).filter(
    (c) =>
      !STANDARD_CONDITIONS.some(
        (std) => std.toLowerCase() === c.type.toLowerCase(),
      ),
  );

  async function handleExec(e: FormEvent) {
    e.preventDefault();
    if (!sandbox) return;
    const trimmed = command.trim();
    if (!trimmed) {
      toast.error('Enter a command to execute');
      return;
    }
    setExecLoading(true);
    setExecError(null);
    try {
      const res = await api.execSandbox(sandbox.id, {
        command: ['/bin/sh', '-c', trimmed],
        user: execUser.trim() || undefined,
        timeout_sec: 60,
      });
      setExecResult(res);
    } catch (err) {
      setExecError(errorMessage(err));
    } finally {
      setExecLoading(false);
    }
  }

  const stdoutText = decodeBase64Output(execResult?.stdout);
  const stderrText = decodeBase64Output(execResult?.stderr);

  return (
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent
        side="right"
        className="w-full sm:max-w-xl overflow-y-auto p-0 gap-0"
      >
        <SheetHeader className="border-b border-border p-5 pr-12">
          <div className="flex flex-wrap items-center gap-2">
            <SheetTitle className="text-base font-semibold">
              {sandbox.name}
            </SheetTitle>
            <StatusBadge status={sandbox.status.phase} />
            <RuntimeBadge runtime={sandbox.spec.runtime} />
          </div>
          <SheetDescription className="flex items-center gap-1.5 font-mono text-[11px]">
            <span>{sandbox.id}</span>
            <CopyButton value={sandbox.id} />
          </SheetDescription>
        </SheetHeader>

        <div className="p-5 space-y-5">
          {/* Lifecycle Actions */}
          <div className="flex flex-wrap items-center gap-2">
            <Button
              type="button"
              size="sm"
              className="h-8 text-xs"
              disabled={!isRunning || busy}
              onClick={() => onOpenConsole(sandbox)}
            >
              <Terminal className="mr-1.5 h-3.5 w-3.5" />
              Open Interactive Terminal
            </Button>
            {isRunning ? (
              <>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-8 text-xs"
                  disabled={busy}
                  onClick={() =>
                    onAction(sandbox, 'Pause', () =>
                      api.pauseSandbox(sandbox.id),
                    )
                  }
                >
                  <Pause className="mr-1.5 h-3.5 w-3.5" />
                  Pause
                </Button>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-8 text-xs"
                  disabled={busy}
                  onClick={() =>
                    onAction(sandbox, 'Hibernate', () =>
                      api.hibernateSandbox(sandbox.id),
                    )
                  }
                >
                  <Moon className="mr-1.5 h-3.5 w-3.5" />
                  Hibernate
                </Button>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-8 text-xs"
                  disabled={busy}
                  onClick={() =>
                    onAction(sandbox, 'Stop', () => api.stopSandbox(sandbox.id))
                  }
                >
                  <Square className="mr-1.5 h-3.5 w-3.5" />
                  Stop
                </Button>
              </>
            ) : isSuspended ? (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-8 text-xs"
                disabled={busy}
                onClick={() =>
                  onAction(sandbox, 'Resume', () =>
                    api.resumeSandbox(sandbox.id),
                  )
                }
              >
                <Play className="mr-1.5 h-3.5 w-3.5" />
                Resume
              </Button>
            ) : (
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-8 text-xs"
                disabled={busy}
                onClick={() =>
                  onAction(sandbox, 'Start', () => api.startSandbox(sandbox.id))
                }
              >
                <Play className="mr-1.5 h-3.5 w-3.5" />
                Start
              </Button>
            )}
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-8 text-xs text-destructive hover:text-destructive"
              disabled={busy}
              onClick={() => onDelete(sandbox)}
            >
              <Trash2 className="mr-1.5 h-3.5 w-3.5" />
              Delete
            </Button>
          </div>

          <Separator />

          {/* Summary Grid */}
          <div className="grid grid-cols-2 gap-3 text-xs">
            <DetailField label="Desired State" value={sandbox.spec.desired_state} />
            <DetailField
              label="Generation"
              value={`${sandbox.status.observed_generation} / ${sandbox.generation}`}
              mono
            />
            <DetailField
              label="Bound Node"
              value={sandbox.binding?.node_id || 'Unbound'}
              mono
            />
            <DetailField
              label="Image"
              value={sandbox.spec.image_ref || '—'}
              mono
            />
            <DetailField
              label="Overlay IP"
              value={sandbox.status.endpoints?.overlay_ip || '—'}
              mono
            />
            <DetailField
              label="MAC Address"
              value={sandbox.status.endpoints?.mac || '—'}
              mono
            />
            <DetailField
              label="Gateway"
              value={sandbox.status.endpoints?.gateway || '—'}
              mono
            />
            <DetailField
              label="Created"
              value={formatDateTime(sandbox.created_at)}
            />
          </div>

          <Separator />

          {/* Conditions Timeline */}
          <section className="space-y-3">
            <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
              Conditions
            </h3>
            <div className="space-y-2">
              {STANDARD_CONDITIONS.map((type) => {
                const cond = conditionMap.get(type.toLowerCase());
                return (
                  <ConditionRow
                    key={type}
                    type={type}
                    condition={cond}
                  />
                );
              })}
              {extraConditions.map((cond) => (
                <ConditionRow
                  key={cond.type}
                  type={cond.type}
                  condition={cond}
                />
              ))}
            </div>
          </section>

          <Separator />

          {/* Quick Exec Runner */}
          <section className="space-y-3">
            <div className="flex items-center justify-between">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
                Quick Exec Runner
              </h3>
              {!isBound ? (
                <span className="text-[11px] text-muted-foreground">
                  Bind to a node to execute commands
                </span>
              ) : null}
            </div>
            <form onSubmit={handleExec} className="space-y-2.5">
              <div className="space-y-1">
                <Label htmlFor="exec-cmd" className="sr-only">
                  Command
                </Label>
                <Input
                  id="exec-cmd"
                  placeholder="uname -a && ls -la /"
                  value={command}
                  onChange={(e) => setCommand(e.target.value)}
                  className="h-8 w-full font-mono text-xs"
                  aria-label="Exec command"
                />
              </div>
              <div className="flex flex-wrap sm:flex-nowrap items-center gap-2">
                <div className="flex-1 min-w-[140px]">
                  <Label htmlFor="exec-user" className="sr-only">
                    User (optional)
                  </Label>
                  <Input
                    id="exec-user"
                    placeholder="User (optional)"
                    value={execUser}
                    onChange={(e) => setExecUser(e.target.value)}
                    className="h-8 w-full font-mono text-xs"
                    aria-label="Exec user"
                  />
                </div>
                <Button
                  type="submit"
                  size="sm"
                  className="h-8 shrink-0 text-xs"
                  disabled={execLoading || !isBound}
                >
                  {execLoading ? (
                    <Loader2 className="mr-1.5 h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <Play className="mr-1.5 h-3.5 w-3.5" />
                  )}
                  Run
                </Button>
              </div>
            </form>

            {execError ? (
              <div
                role="alert"
                className="rounded-md border border-destructive/30 bg-destructive/10 px-3 py-2 text-xs text-destructive"
              >
                {execError}
              </div>
            ) : null}

            {execResult ? (
              <div className="rounded-md border border-border bg-muted/40 p-3 space-y-2">
                <div className="flex flex-wrap items-center gap-2 text-[11px]">
                  <Badge
                    variant="outline"
                    className={
                      execResult.exit_code === 0
                        ? 'border-emerald-500/25 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400'
                        : 'border-destructive/25 bg-destructive/10 text-destructive'
                    }
                  >
                    Exit {execResult.exit_code}
                  </Badge>
                  {execResult.duration_ms !== undefined ? (
                    <span className="font-mono text-muted-foreground">
                      {execResult.duration_ms} ms
                    </span>
                  ) : null}
                  {execResult.timed_out ? (
                    <Badge variant="outline" className="text-amber-600">
                      Timed out
                    </Badge>
                  ) : null}
                </div>
                {stdoutText ? (
                  <div>
                    <div className="text-[10px] font-medium uppercase tracking-wider text-muted-foreground mb-1">
                      stdout
                    </div>
                    <pre className="max-h-48 overflow-auto rounded bg-background/80 p-2 font-mono text-[11px] whitespace-pre-wrap break-all border border-border">
                      {stdoutText}
                    </pre>
                  </div>
                ) : null}
                {stderrText ? (
                  <div>
                    <div className="text-[10px] font-medium uppercase tracking-wider text-destructive mb-1">
                      stderr
                    </div>
                    <pre className="max-h-48 overflow-auto rounded bg-destructive/5 p-2 font-mono text-[11px] text-destructive whitespace-pre-wrap break-all border border-destructive/20">
                      {stderrText}
                    </pre>
                  </div>
                ) : null}
                {!stdoutText && !stderrText ? (
                  <div className="text-[11px] text-muted-foreground italic">
                    (no output)
                  </div>
                ) : null}
              </div>
            ) : null}
          </section>
        </div>
      </SheetContent>
    </Sheet>
  );
}

function DetailField({
  label,
  value,
  mono,
}: {
  label: string;
  value: string;
  mono?: boolean;
}) {
  return (
    <div className="rounded-md border border-border bg-muted/30 px-3 py-2">
      <div className="text-[10px] uppercase tracking-wider text-muted-foreground">
        {label}
      </div>
      <div
        className={`mt-0.5 truncate text-xs font-medium ${mono ? 'font-mono' : ''}`}
        title={value}
      >
        {value}
      </div>
    </div>
  );
}

function ConditionRow({
  type,
  condition,
}: {
  type: string;
  condition?: Condition;
}) {
  const status = condition?.status || 'Unknown';
  return (
    <div className="flex items-start gap-2.5 rounded-md border border-border bg-background/60 px-3 py-2 text-xs">
      <div className="mt-0.5">{conditionIcon(condition?.status)}</div>
      <div className="min-w-0 flex-1 space-y-0.5">
        <div className="flex items-center justify-between gap-2">
          <span className="font-mono font-medium text-[11px]">{type}</span>
          <span
            className={`inline-flex items-center rounded border px-1.5 py-0.5 text-[10px] font-medium ${conditionBadgeClass(condition?.status)}`}
          >
            {status}
          </span>
        </div>
        {condition?.reason || condition?.message ? (
          <div className="text-[11px] text-muted-foreground break-words">
            {condition.reason ? (
              <span className="font-medium text-foreground/80 mr-1.5">
                {condition.reason}
              </span>
            ) : null}
            {condition.message}
          </div>
        ) : (
          <div className="text-[11px] text-muted-foreground/70">
            Not reported yet
          </div>
        )}
      </div>
    </div>
  );
}
