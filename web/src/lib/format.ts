export function formatDateTime(value?: string | null): string {
  if (!value) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return '—';
  return new Intl.DateTimeFormat(undefined, {
    month: 'short',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
  }).format(date);
}

export function relativeTime(value?: string | null): string {
  if (!value) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return '—';

  const seconds = Math.round((date.getTime() - Date.now()) / 1000);
  const formatter = new Intl.RelativeTimeFormat(undefined, { numeric: 'auto' });
  const ranges: Array<[Intl.RelativeTimeFormatUnit, number]> = [
    ['year', 60 * 60 * 24 * 365],
    ['month', 60 * 60 * 24 * 30],
    ['day', 60 * 60 * 24],
    ['hour', 60 * 60],
    ['minute', 60],
    ['second', 1],
  ];

  for (const [unit, unitSeconds] of ranges) {
    if (Math.abs(seconds) >= unitSeconds || unit === 'second') {
      return formatter.format(Math.round(seconds / unitSeconds), unit);
    }
  }
  return 'just now';
}

export function formatMemory(megabytes: number): string {
  if (!Number.isFinite(megabytes) || megabytes <= 0) return '0 MB';
  if (megabytes >= 1024) {
    const gib = megabytes / 1024;
    return `${gib % 1 === 0 ? gib.toFixed(0) : gib.toFixed(1)} GB`;
  }
  return `${Math.round(megabytes)} MB`;
}

export function formatDiskMB(megabytes: number): string {
  return formatMemory(megabytes);
}

export function formatMilliVCPU(milli: number): string {
  if (!Number.isFinite(milli) || milli <= 0) return '0 vCPU';
  const vcpus = milli / 1000;
  return `${vcpus % 1 === 0 ? vcpus.toFixed(0) : vcpus.toFixed(1)} vCPU`;
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let idx = 0;
  let val = bytes;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return `${val % 1 === 0 ? val.toFixed(0) : val.toFixed(1)} ${units[idx]}`;
}

export function clampPercent(value: number, max: number): number {
  if (!Number.isFinite(value) || !Number.isFinite(max) || max <= 0) return 0;
  return Math.min(100, Math.max(0, Math.round((value / max) * 100)));
}

export function shortDigest(digest?: string, length = 14): string {
  if (!digest) return '—';
  if (digest.length <= length + 4) return digest;
  return `${digest.slice(0, length)}…`;
}
