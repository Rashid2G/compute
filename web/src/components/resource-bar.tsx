import { clampPercent } from '@/lib/format';
import { cn } from '@/lib/utils';

export function ResourceBar({
  label,
  allocated,
  actual,
  allocatable,
  format,
  className,
}: {
  label: string;
  allocated: number;
  actual?: number;
  allocatable: number;
  format: (v: number) => string;
  className?: string;
}) {
  const allocPct = clampPercent(allocated, allocatable);
  const actualPct = actual !== undefined ? clampPercent(actual, allocatable) : 0;

  return (
    <div className={cn('space-y-1', className)}>
      <div className="flex items-center justify-between gap-2 text-[11px]">
        <span className="font-medium text-muted-foreground">{label}</span>
        <span className="font-mono tabular text-foreground">
          {format(allocated)}
          <span className="text-muted-foreground"> / {format(allocatable)}</span>
        </span>
      </div>
      <div className="relative h-1.5 w-full overflow-hidden rounded-full bg-secondary">
        <div
          className={cn(
            'absolute inset-y-0 left-0 rounded-full transition-[width] duration-300',
            allocPct >= 90
              ? 'bg-destructive/60'
              : allocPct >= 70
                ? 'bg-amber-500/60'
                : 'bg-primary/40',
          )}
          style={{ width: `${allocPct}%` }}
          title={`Allocated: ${format(allocated)} (${allocPct}%)`}
        />
        {actual !== undefined && actualPct > 0 ? (
          <div
            className={cn(
              'absolute inset-y-0 left-0 rounded-full transition-[width] duration-300',
              actualPct >= 90
                ? 'bg-destructive'
                : actualPct >= 70
                  ? 'bg-amber-500'
                  : 'bg-emerald-500',
            )}
            style={{ width: `${actualPct}%` }}
            title={`Actual usage: ${format(actual)} (${actualPct}%)`}
          />
        ) : null}
      </div>
      {actual !== undefined ? (
        <div className="flex items-center justify-between text-[10px] font-mono text-muted-foreground">
          <span>Actual: {format(actual)}</span>
          <span>{allocPct}% reserved</span>
        </div>
      ) : null}
    </div>
  );
}
