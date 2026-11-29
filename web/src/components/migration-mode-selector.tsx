import { useId } from 'react';
import type { MigrationMode } from '@/lib/types';
import { cn } from '@/lib/utils';

export interface MigrationModeSummaryCounts {
  running: number;
  paused: number;
  stopped: number;
}

export interface MigrationModeSelectorProps {
  mode: MigrationMode;
  onChange: (mode: MigrationMode) => void;
  disabled?: boolean;
  isRunning?: boolean;
  isBulk?: boolean;
  summaryCounts?: MigrationModeSummaryCounts;
}

export function MigrationModeSelector({
  mode,
  onChange,
  disabled = false,
  isRunning = false,
  isBulk = false,
  summaryCounts,
}: MigrationModeSelectorProps) {
  const groupName = useId();
  const readyCount = summaryCounts ? summaryCounts.paused + summaryCounts.stopped : 0;
  const runningCount = summaryCounts ? summaryCounts.running : 0;

  const deferredDesc = isBulk
    ? 'Paused and stopped sandboxes migrate immediately. Running sandboxes stay untouched on their current node and auto-migrate when stopped or paused.'
    : isRunning
      ? 'Keep this sandbox running now and automatically migrate it once it is stopped or paused.'
      : 'Paused and stopped sandboxes migrate immediately; if running, migration waits until the sandbox is stopped or paused.';

  const forceDesc = isBulk
    ? 'Migrate every sandbox right away. Running sandboxes pre-copy disk, pause, transfer delta + memory snapshot, and resume on the target.'
    : isRunning
      ? 'Pre-copy disk, pause to save memory state, transfer delta + snapshot, and resume on the destination node.'
      : 'Migrate every selected sandbox right away, pausing any running sandboxes and resuming them automatically on the target.';

  return (
    <div
      role="radiogroup"
      aria-label="Migration Procedure"
      className="space-y-2"
    >
      <div className="font-mono text-[10px] font-semibold uppercase tracking-wider text-muted-foreground">
        Migration Procedure
      </div>

      <label
        className={cn(
          'flex items-start gap-2.5 border p-2.5 transition-colors select-none',
          disabled ? 'cursor-not-allowed opacity-60' : 'cursor-pointer',
          mode === 'deferred'
            ? 'border-primary bg-primary/5'
            : 'border-border bg-background hover:bg-muted/30',
        )}
      >
        <input
          type="radio"
          name={groupName}
          value="deferred"
          checked={mode === 'deferred'}
          onChange={() => onChange('deferred')}
          disabled={disabled}
          className="mt-0.5 accent-primary"
        />
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="text-xs font-medium text-foreground">
              Migrate paused &amp; stopped only
            </span>
            <span className="border border-success/40 bg-success/10 px-1 py-0.5 font-mono text-[9px] uppercase text-success">
              No interruption
            </span>
          </div>
          <p className="text-[11px] leading-relaxed text-muted-foreground">
            {deferredDesc}
          </p>
          {summaryCounts && (
            <div className="font-mono text-[10px] text-foreground/80 tabular">
              Immediate: {readyCount} paused/stopped · Deferred until pause/stop: {runningCount} running
            </div>
          )}
        </div>
      </label>

      <label
        className={cn(
          'flex items-start gap-2.5 border p-2.5 transition-colors select-none',
          disabled ? 'cursor-not-allowed opacity-60' : 'cursor-pointer',
          mode === 'force'
            ? 'border-warning bg-warning/5'
            : 'border-border bg-background hover:bg-muted/30',
        )}
      >
        <input
          type="radio"
          name={groupName}
          value="force"
          checked={mode === 'force'}
          onChange={() => onChange('force')}
          disabled={disabled}
          className="mt-0.5 accent-primary"
        />
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="text-xs font-medium text-foreground">
              Force migrate all (pause &amp; resume)
            </span>
            <span className="border border-warning/40 bg-warning/10 px-1 py-0.5 font-mono text-[9px] uppercase text-warning">
              Pause → Resume
            </span>
          </div>
          <p className="text-[11px] leading-relaxed text-muted-foreground">
            {forceDesc}
          </p>
          {summaryCounts && (
            <div className="font-mono text-[10px] text-foreground/80 tabular">
              Immediate total: {readyCount + runningCount} ({runningCount} pause → resume, {readyCount} paused/stopped)
            </div>
          )}
        </div>
      </label>
    </div>
  );
}
