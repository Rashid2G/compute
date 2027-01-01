import type { RuntimeKind } from '@/lib/types';
import { cn } from '@/lib/utils';

const PHASE_STYLES: Record<string, { dot: string; className: string }> = {
  running: {
    dot: 'bg-emerald-500',
    className: 'border-emerald-500/25 bg-emerald-500/10 text-emerald-500 dark:text-emerald-400',
  },
  ready: {
    dot: 'bg-emerald-500',
    className: 'border-emerald-500/25 bg-emerald-500/10 text-emerald-500 dark:text-emerald-400',
  },
  active: {
    dot: 'bg-emerald-500',
    className: 'border-emerald-500/25 bg-emerald-500/10 text-emerald-500 dark:text-emerald-400',
  },
  bound: {
    dot: 'bg-emerald-500',
    className: 'border-emerald-500/25 bg-emerald-500/10 text-emerald-500 dark:text-emerald-400',
  },
  available: {
    dot: 'bg-emerald-500',
    className: 'border-emerald-500/25 bg-emerald-500/10 text-emerald-500 dark:text-emerald-400',
  },
  succeeded: {
    dot: 'bg-emerald-500',
    className: 'border-emerald-500/25 bg-emerald-500/10 text-emerald-500 dark:text-emerald-400',
  },
  completed: {
    dot: 'bg-emerald-500',
    className: 'border-emerald-500/25 bg-emerald-500/10 text-emerald-500 dark:text-emerald-400',
  },
  pending: {
    dot: 'bg-amber-500 animate-pulse',
    className: 'border-amber-500/25 bg-amber-500/10 text-amber-600 dark:text-amber-400',
  },
  provisioning: {
    dot: 'bg-amber-500 animate-pulse',
    className: 'border-amber-500/25 bg-amber-500/10 text-amber-600 dark:text-amber-400',
  },
  starting: {
    dot: 'bg-amber-500 animate-pulse',
    className: 'border-amber-500/25 bg-amber-500/10 text-amber-600 dark:text-amber-400',
  },
  migrating: {
    dot: 'bg-purple-500 animate-pulse',
    className: 'border-purple-500/25 bg-purple-500/10 text-purple-600 dark:text-purple-400',
  },
  transferring: {
    dot: 'bg-purple-500 animate-pulse',
    className: 'border-purple-500/25 bg-purple-500/10 text-purple-600 dark:text-purple-400',
  },
  precopy: {
    dot: 'bg-purple-500 animate-pulse',
    className: 'border-purple-500/25 bg-purple-500/10 text-purple-600 dark:text-purple-400',
  },
  suspended: {
    dot: 'bg-sky-500',
    className: 'border-sky-500/25 bg-sky-500/10 text-sky-600 dark:text-sky-400',
  },
  paused: {
    dot: 'bg-sky-500',
    className: 'border-sky-500/25 bg-sky-500/10 text-sky-600 dark:text-sky-400',
  },
  hibernated: {
    dot: 'bg-sky-500',
    className: 'border-sky-500/25 bg-sky-500/10 text-sky-600 dark:text-sky-400',
  },
  stopped: {
    dot: 'bg-zinc-500',
    className: 'border-border bg-secondary text-muted-foreground',
  },
  terminating: {
    dot: 'bg-zinc-400 animate-pulse',
    className: 'border-zinc-500/25 bg-zinc-500/10 text-muted-foreground',
  },
  cordoned: {
    dot: 'bg-amber-500',
    className: 'border-amber-500/25 bg-amber-500/10 text-amber-600 dark:text-amber-400',
  },
  failed: {
    dot: 'bg-destructive',
    className: 'border-destructive/25 bg-destructive/10 text-destructive',
  },
  notready: {
    dot: 'bg-destructive',
    className: 'border-destructive/25 bg-destructive/10 text-destructive',
  },
  offline: {
    dot: 'bg-destructive',
    className: 'border-destructive/25 bg-destructive/10 text-destructive',
  },
};

export function StatusBadge({
  status,
  className,
}: {
  status?: string | null;
  className?: string;
}) {
  const raw = status?.trim() || 'Unknown';
  const key = raw.toLowerCase().replace(/[\s_-]+/g, '');
  const style = PHASE_STYLES[key] ?? {
    dot: 'bg-muted-foreground',
    className: 'border-border bg-secondary text-muted-foreground',
  };

  return (
    <span
      className={cn(
        'inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 text-[11px] font-medium whitespace-nowrap',
        style.className,
        className,
      )}
    >
      <span className={cn('h-1.5 w-1.5 rounded-full shrink-0', style.dot)} />
      {raw}
    </span>
  );
}

const RUNTIME_STYLES: Record<string, { label: string; className: string }> = {
  firecracker: {
    label: 'Firecracker',
    className: 'border-orange-500/25 bg-orange-500/10 text-orange-600 dark:text-orange-400',
  },
  qemu: {
    label: 'QEMU',
    className: 'border-sky-500/25 bg-sky-500/10 text-sky-600 dark:text-sky-400',
  },
  podman: {
    label: 'Podman',
    className: 'border-violet-500/25 bg-violet-500/10 text-violet-600 dark:text-violet-400',
  },
};

export function RuntimeBadge({
  runtime,
  className,
}: {
  runtime?: RuntimeKind | string;
  className?: string;
}) {
  const key = (runtime || '').toLowerCase();
  const cfg = RUNTIME_STYLES[key] ?? {
    label: runtime || 'Unknown',
    className: 'border-border bg-secondary text-muted-foreground',
  };
  return (
    <span
      className={cn(
        'inline-flex items-center rounded-md border px-2 py-0.5 font-mono text-[11px] font-medium whitespace-nowrap',
        cfg.className,
        className,
      )}
    >
      {cfg.label}
    </span>
  );
}
