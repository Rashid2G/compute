export { cn } from "cn"

export function dedupeWorkerPools<T extends { id: string; name: string }>(
  pools: T[] | null | undefined,
): T[] {
  if (!pools || pools.length === 0) return [];
  const byKey = new Map<string, T>();
  for (const pool of pools) {
    if (!pool) continue;
    const key = (pool.name || pool.id || '').trim().toLowerCase();
    if (!key) continue;
    const existing = byKey.get(key);
    if (!existing) {
      byKey.set(key, pool);
      continue;
    }
    const existingCanonical = (existing.id || '').trim().toLowerCase() === key;
    const candidateCanonical = (pool.id || '').trim().toLowerCase() === key;
    if (!existingCanonical && candidateCanonical) {
      byKey.set(key, pool);
    }
  }
  return Array.from(byKey.values());
}
