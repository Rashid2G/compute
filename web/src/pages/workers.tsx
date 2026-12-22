import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertTriangle,
  ArrowRightLeft,
  Ban,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Copy,
  Cpu,
  Edit3,
  HardDrive,
  KeyRound,
  Loader2,
  MemoryStick,
  Plus,
  RotateCw,
  Scale,
  Search,
  Server,
  ShieldCheck,
  Terminal,
  Trash2,
  UserPlus,
  Wrench,
  X,
} from 'lucide-react';
import { toast } from 'sonner';

import { TailscaleServePanel } from '@/components/tailscale-serve-panel';
import { WorkerProvisionModal } from '@/components/worker-provision-modal';
import { WorkerShellModal } from '@/components/worker-shell-modal';
import { api, errorMessage } from '@/lib/api';
import { formatMemory, formatRelativeTime } from '@/lib/format';
import type {
  ClusterSchedulingPolicy,
  DaemonConfig,
  StatsResult,
  VM,
  VolumeRecord,
  WorkerNodeRecord,
  WorkerPoolRecord,
  WorkerTokenRecord,
} from '@/lib/types';
import type {
  NodeInviteCreateRequest,
  NodeInviteResponse,
  NodeReachabilityResponse,
  RuntimeCapability,
  TailscaleStatusResponse,
} from '@/lib/types.generated';
import { cn, dedupeWorkerPools } from '@/lib/utils';

export interface JoinedNodeEvent {
  node?: {
    id?: string;
    name?: string;
    pool_id?: string;
    total_vcpus?: number;
    total_mem_mb?: number;
    total_disk_mb?: number;
  };
  runtimes?: Record<string, RuntimeCapability>;
}

interface WorkersPageProps {
  workers?: WorkerNodeRecord[];
  pools?: WorkerPoolRecord[];
  workerTokens?: WorkerTokenRecord[];
  nodeInvites?: NodeInviteResponse[];
  lastJoinedNode?: JoinedNodeEvent | null;
  schedulingPolicy?: ClusterSchedulingPolicy | null;
  stats?: StatsResult | null;
  vms?: VM[];
  volumes?: VolumeRecord[];
  config?: DaemonConfig | null;
  isAdmin?: boolean;
  wsConnected?: boolean;
  onRefresh?: () => void;
}

const RUNTIME_PILL_ORDER: Array<{ key: string; label: string }> = [
  { key: 'firecracker', label: 'FC' },
  { key: 'qemu', label: 'QEMU' },
  { key: 'podman', label: 'Podman' },
];

const INVITE_EXPIRY_OPTIONS: Array<{ label: string; seconds: number }> = [
  { label: '15m', seconds: 900 },
  { label: '1h', seconds: 3600 },
  { label: '24h', seconds: 86400 },
  { label: '7d', seconds: 604800 },
];

const INVITE_RUNTIME_OPTIONS = ['auto', 'firecracker', 'qemu', 'podman'] as const;

function safeParseObject(raw?: string | null): Record<string, unknown> | null {
  if (!raw || typeof raw !== 'string') return null;
  const trimmed = raw.trim();
  if (!trimmed || trimmed === '{}') return null;
  try {
    const parsed: unknown = JSON.parse(trimmed);
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      return parsed as Record<string, unknown>;
    }
  } catch {
    // Ignore malformed JSON
  }
  return null;
}

function normalizeRuntimeMap(
  input?: Record<string, RuntimeCapability> | null,
): Record<string, RuntimeCapability> {
  const out: Record<string, RuntimeCapability> = {};
  if (!input || typeof input !== 'object') return out;
  for (const [k, v] of Object.entries(input)) {
    if (v && typeof v === 'object') {
      out[k.toLowerCase()] = v;
    }
  }
  return out;
}

function parseWorkerRuntimes(
  node: WorkerNodeRecord,
): Record<string, RuntimeCapability> {
  const runtimesRaw = (node as WorkerNodeRecord & { runtimes_json?: string })
    .runtimes_json;
  const parsedRuntimes = safeParseObject(runtimesRaw);
  if (parsedRuntimes && Object.keys(parsedRuntimes).length > 0) {
    return normalizeRuntimeMap(
      parsedRuntimes as unknown as Record<string, RuntimeCapability>,
    );
  }

  const caps = safeParseObject(node.capabilities_json);
  if (caps) {
    if (caps.runtimes && typeof caps.runtimes === 'object') {
      return normalizeRuntimeMap(
        caps.runtimes as Record<string, RuntimeCapability>,
      );
    }
    const inferred: Record<string, RuntimeCapability> = {};
    if (typeof caps.firecracker === 'boolean' || typeof caps.kvm === 'boolean') {
      inferred.firecracker = {
        kind: 'firecracker',
        available: Boolean(caps.firecracker ?? caps.kvm),
        version: node.fc_version || undefined,
        requires_kvm: true,
        supports_suspend: true,
        supports_disk_export: true,
        supports_console: true,
        supports_bridge_net: true,
        reason_unavailable:
          caps.kvm === false ? '/dev/kvm unavailable on host' : undefined,
      };
    }
    if (typeof caps.qemu === 'boolean') {
      inferred.qemu = {
        kind: 'qemu',
        available: Boolean(caps.qemu),
        requires_kvm: false,
        supports_suspend: false,
        supports_disk_export: true,
        supports_console: true,
        supports_bridge_net: true,
      };
    }
    if (typeof caps.podman === 'boolean') {
      inferred.podman = {
        kind: 'podman',
        available: Boolean(caps.podman),
        requires_kvm: false,
        supports_suspend: false,
        supports_disk_export: false,
        supports_console: true,
        supports_bridge_net: true,
      };
    }
    if (Object.keys(inferred).length > 0) return inferred;
  }

  return {};
}

function buildRuntimeTooltip(label: string, cap?: RuntimeCapability): string {
  if (!cap) {
    return `${label}: unavailable (not reported by node)`;
  }
  if (!cap.available) {
    return `${label}: unavailable${cap.reason_unavailable ? ` — ${cap.reason_unavailable}` : ''}`;
  }
  const parts: string[] = [`${label}: available`];
  if (cap.version) parts.push(`v${cap.version}`);
  const flags: string[] = [];
  if (cap.supports_suspend) flags.push('suspend');
  if (cap.supports_console) flags.push('console');
  if (cap.supports_disk_export) flags.push('disk-export');
  if (cap.supports_bridge_net) flags.push('bridge-net');
  if (flags.length > 0) parts.push(`(${flags.join(', ')})`);
  return parts.join(' ');
}

function RuntimeCapabilityPills({
  runtimes,
  compact = false,
}: {
  runtimes: Record<string, RuntimeCapability>;
  compact?: boolean;
}) {
  return (
    <div className="inline-flex flex-wrap items-center gap-1">
      {RUNTIME_PILL_ORDER.map(({ key, label }) => {
        const cap = runtimes[key];
        const available = Boolean(cap?.available);
        return (
          <span
            key={key}
            title={buildRuntimeTooltip(label, cap)}
            className={cn(
              'inline-flex items-center gap-0.5 border font-mono uppercase tracking-tight',
              compact ? 'px-1 py-0 text-[9.5px]' : 'px-1.5 py-0.5 text-[10px]',
              available
                ? 'border-success/40 bg-success/10 text-success'
                : 'border-border bg-muted/30 text-muted-foreground',
            )}
          >
            <span>{label}</span>
            {available && <Check className="h-2.5 w-2.5" />}
          </span>
        );
      })}
    </div>
  );
}

function parseLabelPairs(input: string): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  const entries = input
    .split(/[\n,]+/)
    .map((s) => s.trim())
    .filter(Boolean);
  for (const entry of entries) {
    const idx = entry.indexOf('=');
    if (idx <= 0) continue;
    const k = entry.slice(0, idx).trim();
    const v = entry.slice(idx + 1).trim();
    if (k && v) out[k] = v;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function formatUnixExpiry(unixSec?: number | null): string {
  if (!unixSec || !Number.isFinite(unixSec)) return '—';
  return formatRelativeTime(new Date(unixSec * 1000).toISOString());
}

function inviteStatus(inv: NodeInviteResponse): {
  label: string;
  tone: 'active' | 'revoked' | 'expired' | 'exhausted';
} {
  if (inv.revoked_at) return { label: 'Revoked', tone: 'revoked' };
  const nowSec = Math.floor(Date.now() / 1000);
  if (inv.expires_at && inv.expires_at <= nowSec) {
    return { label: 'Expired', tone: 'expired' };
  }
  if (inv.max_uses > 0 && inv.use_count >= inv.max_uses) {
    return { label: 'Used', tone: 'exhausted' };
  }
  return { label: 'Active', tone: 'active' };
}

function shellQuote(val: string): string {
  return `'${val.replace(/'/g, `'\\''`)}'`;
}

export function isLoopbackURL(raw?: string | null): boolean {
  const trimmed = (raw || '').trim();
  if (!trimmed) return false;
  try {
    const withScheme = /^[a-zA-Z][a-zA-Z0-9+.-]*:\/\//.test(trimmed)
      ? trimmed
      : `http://${trimmed}`;
    const host = new URL(withScheme).hostname.toLowerCase();
    return (
      host === 'localhost' ||
      host === '127.0.0.1' ||
      host === '::1' ||
      host === '[::1]' ||
      host === '0.0.0.0' ||
      host.startsWith('127.')
    );
  } catch {
    return /^(localhost|127\.|\[?::1\]?|0\.0\.0\.0)/i.test(trimmed);
  }
}

export function hasCustomRuntimes(runtimes?: string[] | null): boolean {
  if (!runtimes || runtimes.length === 0) return false;
  const normalized = runtimes
    .map((r) => r.trim().toLowerCase())
    .filter(Boolean);
  if (normalized.length === 0) return false;
  return !(normalized.length === 1 && normalized[0] === 'auto');
}

export function buildWorkerJoinCommands(params: {
  origin: string;
  token: string;
  pool: string;
  name?: string;
  runtimes?: string[] | null;
  serverInstallCommand?: string;
  serverComposeCommand?: string;
}): {
  installCmd: string;
  composeCmd: string;
  binaryCmd: string;
} {
  const origin = params.origin.trim().replace(/\/+$/, '');
  const token = params.token || '';
  const pool = (params.pool || 'default').trim() || 'default';
  const name = (params.name || '').trim();
  const customRuntimes = hasCustomRuntimes(params.runtimes);
  const rtCSV = customRuntimes
    ? (params.runtimes || [])
        .map((r) => r.trim().toLowerCase())
        .filter((r) => r && r !== 'auto')
        .join(',')
    : '';
  const nameFlag = name ? ` --name ${shellQuote(name)}` : '';
  const runtimesFlag = rtCSV ? ` --runtimes ${shellQuote(rtCSV)}` : '';
  const runtimesEnv = rtCSV ? ` COMPUTE_RUNTIMES=${shellQuote(rtCSV)}` : '';

  const installCmd =
    params.serverInstallCommand ||
    `curl -fsSL ${origin}/join/install.sh | sudo COMPUTE_JOIN_TOKEN="${token}" sh -s -- --control-plane ${shellQuote(origin)} --pool ${shellQuote(pool)}${nameFlag}${runtimesFlag}`;
  const composeCmd =
    params.serverComposeCommand ||
    `COMPUTE_JOIN_TOKEN="${token}" COMPUTE_CONTROL_PLANE=${shellQuote(origin)} COMPUTE_POOL_ID=${shellQuote(pool)}${runtimesEnv} docker compose -f docker-compose.worker.yml up -d`;
  const binaryCmd = `sudo COMPUTE_JOIN_TOKEN="${token}" compute-worker join --control-plane ${shellQuote(origin)} --pool ${shellQuote(pool)}${nameFlag}${runtimesFlag} --run`;

  return { installCmd, composeCmd, binaryCmd };
}

export function formatAdvancedOptionsSummary(params: {
  runtimes: string[];
  autoProvision: boolean;
  reusable: boolean;
  maxUses: string;
  expirySeconds: number;
  labels: string;
}): string {
  const parts: string[] = [];
  if (hasCustomRuntimes(params.runtimes)) {
    const list = params.runtimes.filter((r) => r !== 'auto').join(', ');
    parts.push(
      params.autoProvision ? `${list} (auto-provision)` : list,
    );
  } else {
    parts.push('Auto-detect runtimes');
  }

  if (params.reusable) {
    const max = Math.max(0, Math.round(Number(params.maxUses) || 0));
    parts.push(max > 0 ? `Reusable (${max} uses)` : 'Reusable');
  } else {
    parts.push('Single-use');
  }

  const expOpt = INVITE_EXPIRY_OPTIONS.find(
    (o) => o.seconds === params.expirySeconds,
  );
  parts.push(expOpt ? expOpt.label : `${params.expirySeconds}s`);

  const parsedLabels = parseLabelPairs(params.labels);
  if (parsedLabels) {
    const count = Object.keys(parsedLabels).length;
    parts.push(`${count} ${count === 1 ? 'label' : 'labels'}`);
  }

  return parts.join(' · ');
}

const DEFAULT_POLICY: ClusterSchedulingPolicy = {
  strategy: 'least_loaded',
  cpu_weight: 0.4,
  memory_weight: 0.4,
  disk_weight: 0.2,
  cpu_soft_overcommit_ratio: 1.5,
  cpu_hard_overcommit_ratio: 3.0,
  cpu_share_weight_base: 1024,
  memory_hard_guarantee: true,
  idle_ram_snapshot_enabled: false,
  idle_threshold_seconds: 900,
  auto_reclaim_on_pressure: true,
  host_reserved_vcpus: 1,
  host_reserved_memory_mb: 512,
  host_reserved_disk_mb: 4096,
  disk_hard_enforcement: true,
};

type PolicyNumericField =
  | 'cpu_soft_overcommit_ratio'
  | 'cpu_hard_overcommit_ratio'
  | 'cpu_share_weight_base'
  | 'cpu_weight'
  | 'memory_weight'
  | 'disk_weight'
  | 'idle_threshold_seconds'
  | 'host_reserved_vcpus'
  | 'host_reserved_memory_mb'
  | 'host_reserved_disk_mb';

function policyToDraftStrings(
  p: ClusterSchedulingPolicy,
): Record<PolicyNumericField, string> {
  return {
    cpu_soft_overcommit_ratio: String(p.cpu_soft_overcommit_ratio ?? 1.5),
    cpu_hard_overcommit_ratio: String(p.cpu_hard_overcommit_ratio ?? 3.0),
    cpu_share_weight_base: String(p.cpu_share_weight_base ?? 1024),
    cpu_weight: String(p.cpu_weight ?? 0.4),
    memory_weight: String(p.memory_weight ?? 0.4),
    disk_weight: String(p.disk_weight ?? 0.2),
    idle_threshold_seconds: String(p.idle_threshold_seconds ?? 900),
    host_reserved_vcpus: String(p.host_reserved_vcpus ?? 1),
    host_reserved_memory_mb: String(p.host_reserved_memory_mb ?? 512),
    host_reserved_disk_mb: String(p.host_reserved_disk_mb ?? 4096),
  };
}

export function WorkersPage({
  workers: propWorkers,
  pools: propPools,
  workerTokens: propTokens,
  nodeInvites: propInvites,
  lastJoinedNode = null,
  schedulingPolicy: propPolicy,
  stats,
  vms = [],
  volumes = [],
  config = null,
  isAdmin = true,
  wsConnected = false,
  onRefresh,
}: WorkersPageProps) {
  const [workers, setWorkers] = useState<WorkerNodeRecord[]>(propWorkers || []);
  const [pools, setPools] = useState<WorkerPoolRecord[]>(() => dedupeWorkerPools(propPools));
  const [tokens, setTokens] = useState<WorkerTokenRecord[]>(propTokens || []);
  const [invites, setInvites] = useState<NodeInviteResponse[]>(propInvites || []);
  const [policy, setPolicy] = useState<ClusterSchedulingPolicy>(
    propPolicy ?? DEFAULT_POLICY,
  );
  const [policyNums, setPolicyNums] = useState<Record<PolicyNumericField, string>>(
    () => policyToDraftStrings(propPolicy ?? DEFAULT_POLICY),
  );
  const [policyDirty, setPolicyDirty] = useState(false);
  const policyDirtyRef = useRef(false);
  const [savingPolicy, setSavingPolicy] = useState(false);
  const [loading, setLoading] = useState(false);

  const [search, setSearch] = useState('');
  const [poolFilter, setPoolFilter] = useState('all');
  const [expandedNodeIds, setExpandedNodeIds] = useState<Record<string, boolean>>({});
  const [enrollOpen, setEnrollOpen] = useState(false);
  const [newTokenName, setNewTokenName] = useState('');
  const [newTokenPool, setNewTokenPool] = useState('default');
  const [generatedToken, setGeneratedToken] = useState<string | null>(null);
  const [generatedTokenName, setGeneratedTokenName] = useState('');
  const [enrollTab, setEnrollTab] = useState<'docker' | 'binary'>('docker');
  const [copiedToken, setCopiedToken] = useState(false);

  // Add Worker Wizard state
  const [inviteOpen, setInviteOpen] = useState(false);
  const [inviteStep, setInviteStep] = useState<1 | 2>(1);
  const [inviteName, setInviteName] = useState('');
  const [invitePool, setInvitePool] = useState('default');
  const [inviteLabels, setInviteLabels] = useState('');
  const [inviteReusable, setInviteReusable] = useState(false);
  const [inviteMaxUses, setInviteMaxUses] = useState('5');
  const [inviteExpiry, setInviteExpiry] = useState(86400);
  const [inviteRuntimes, setInviteRuntimes] = useState<string[]>(['auto']);
  const [inviteAutoProvision, setInviteAutoProvision] = useState(false);
  const [inviteControlPlaneURL, setInviteControlPlaneURL] = useState('');
  const [inviteAddressExpanded, setInviteAddressExpanded] = useState(false);
  const [inviteAdvancedOpen, setInviteAdvancedOpen] = useState(false);
  const [reachability, setReachability] =
    useState<NodeReachabilityResponse | null>(null);
  const [tailscaleStatus, setTailscaleStatus] =
    useState<TailscaleStatusResponse | null>(null);
  const [tailscaleLoading, setTailscaleLoading] = useState(false);
  const [creatingInvite, setCreatingInvite] = useState(false);
  const [createdInvite, setCreatedInvite] = useState<NodeInviteResponse | null>(null);
  const [inviteCmdTab, setInviteCmdTab] = useState<'curl' | 'compose' | 'binary'>('curl');
  const [copiedInviteCmd, setCopiedInviteCmd] = useState(false);
  const [joinBaseline, setJoinBaseline] = useState<JoinedNodeEvent | null>(null);
  const [joinedConfirmation, setJoinedConfirmation] = useState<JoinedNodeEvent | null>(null);

  // Revoke / Rollback Worker confirmation modal state
  const [revokeNodeTarget, setRevokeNodeTarget] = useState<WorkerNodeRecord | null>(null);
  const [rollbackUninstallHost, setRollbackUninstallHost] = useState(true);
  const [rollbackKeepData, setRollbackKeepData] = useState(false);
  const [rollbackRemoveRecord, setRollbackRemoveRecord] = useState(true);
  const [rollingBack, setRollingBack] = useState(false);
  const [shellNodeTarget, setShellNodeTarget] = useState<WorkerNodeRecord | null>(null);
  const [provisionNodeTarget, setProvisionNodeTarget] = useState<WorkerNodeRecord | null>(null);

  const [createPoolOpen, setCreatePoolOpen] = useState(false);
  const [newPoolName, setNewPoolName] = useState('');

  // Edit Node modal state
  const [editNodeTarget, setEditNodeTarget] = useState<WorkerNodeRecord | null>(null);
  const [editPoolId, setEditPoolId] = useState('default');
  const [editStatus, setEditStatus] = useState('ready');
  const [editAllocVcpus, setEditAllocVcpus] = useState('0');
  const [editAllocMemMb, setEditAllocMemMb] = useState('0');
  const [editAllocDiskGb, setEditAllocDiskGb] = useState('0');

  // Pool Migration modal state
  const [migratePoolTarget, setMigratePoolTarget] = useState<WorkerPoolRecord | null>(null);
  const [migrateDestPool, setMigrateDestPool] = useState('');
  const [migrateDestWorker, setMigrateDestWorker] = useState('');
  const [migrateWorkersFlag, setMigrateWorkersFlag] = useState(false);

  // Worker Migration modal state
  const [migrateWorkerTarget, setMigrateWorkerTarget] = useState<WorkerNodeRecord | null>(null);
  const [migrateWorkerDestWorker, setMigrateWorkerDestWorker] = useState('');
  const [migrateWorkerDestPool, setMigrateWorkerDestPool] = useState('');
  const [migrateWorkerCordon, setMigrateWorkerCordon] = useState(true);

  const applyServerPolicy = useCallback((next: ClusterSchedulingPolicy) => {
    setPolicy(next);
    setPolicyNums(policyToDraftStrings(next));
  }, []);

  const loadInvites = useCallback(async (force = false) => {
    if (!force && propInvites !== undefined) return;
    if (!isAdmin) return;
    try {
      const list = await api.listNodeInvites();
      setInvites(Array.isArray(list) ? list : []);
    } catch {
      // Ignore if endpoint unavailable on older daemons/mocks
    }
  }, [isAdmin, propInvites]);

  const loadData = useCallback(async () => {
    if (wsConnected) return;
    setLoading(true);
    try {
      const [wRes, pRes, tRes, invRes, polRes] = await Promise.allSettled([
        api.listWorkers(),
        api.listPools(),
        api.listWorkerTokens(),
        isAdmin ? api.listNodeInvites() : Promise.resolve([]),
        isAdmin ? api.getSchedulingPolicy() : Promise.resolve(null),
      ]);
      if (wRes.status === 'fulfilled') setWorkers(wRes.value || []);
      if (pRes.status === 'fulfilled') setPools(dedupeWorkerPools(pRes.value));
      if (tRes.status === 'fulfilled') setTokens(tRes.value || []);
      if (invRes.status === 'fulfilled') setInvites(Array.isArray(invRes.value) ? invRes.value : []);
      if (polRes.status === 'fulfilled' && polRes.value && !policyDirtyRef.current) {
        applyServerPolicy(polRes.value);
      }
    } finally {
      setLoading(false);
    }
  }, [isAdmin, wsConnected, applyServerPolicy]);

  useEffect(() => {
    if (propWorkers) setWorkers(propWorkers);
  }, [propWorkers]);

  useEffect(() => {
    if (propPools) setPools(dedupeWorkerPools(propPools));
  }, [propPools]);

  useEffect(() => {
    if (propTokens) setTokens(propTokens);
  }, [propTokens]);

  useEffect(() => {
    if (propInvites !== undefined) setInvites(propInvites);
  }, [propInvites]);

  useEffect(() => {
    if (propPolicy && !policyDirtyRef.current) {
      applyServerPolicy(propPolicy);
    }
  }, [propPolicy, applyServerPolicy]);

  useEffect(() => {
    if (!wsConnected) {
      void loadData();
    }
  }, [loadData, wsConnected]);

  // Surface live node.joined WS events inside Step 2 of the Invite Node wizard
  useEffect(() => {
    if (!inviteOpen || inviteStep !== 2) return;
    if (!lastJoinedNode) return;
    if (lastJoinedNode === joinBaseline) return;
    const sameNode =
      lastJoinedNode.node?.id &&
      joinBaseline?.node?.id &&
      lastJoinedNode.node.id === joinBaseline.node.id &&
      lastJoinedNode.node?.name === joinBaseline.node?.name;
    if (sameNode) return;
    setJoinedConfirmation(lastJoinedNode);
    void loadData();
    void loadInvites(true);
    onRefresh?.();
  }, [lastJoinedNode, joinBaseline, inviteOpen, inviteStep, loadData, loadInvites, onRefresh]);

  const sandboxesByWorker = useMemo(() => {
    const map: Record<string, VM[]> = {};
    for (const vm of vms) {
      const key = vm.worker_id || 'nod_host_local';
      if (!map[key]) map[key] = [];
      map[key].push(vm);
    }
    return map;
  }, [vms]);

  const filteredWorkers = useMemo(() => {
    return workers.filter((w) => {
      const q = search.trim().toLowerCase();
      const matchesQ =
        !q ||
        w.name.toLowerCase().includes(q) ||
        w.id.toLowerCase().includes(q) ||
        w.underlay_ip.toLowerCase().includes(q) ||
        w.pool_id.toLowerCase().includes(q);
      const matchesPool = poolFilter === 'all' || w.pool_id === poolFilter;
      return matchesQ && matchesPool;
    });
  }, [workers, search, poolFilter]);

  const totalVCPUs = useMemo(
    () =>
      workers.reduce((acc, w) => acc + (w.allocated_vcpus || w.total_vcpus || 0), 0) ||
      stats?.resource_limits?.max_total_vcpus ||
      0,
    [workers, stats],
  );
  const usedVCPUs = useMemo(() => {
    const sum = workers.reduce((acc, w) => acc + (w.used_vcpus ?? 0), 0);
    return sum || stats?.running_vcpus || 0;
  }, [workers, stats]);

  const totalMemMB = useMemo(
    () =>
      workers.reduce((acc, w) => acc + (w.allocated_mem_mb || w.total_mem_mb || 0), 0) ||
      stats?.resource_limits?.max_total_memory_mb ||
      0,
    [workers, stats],
  );
  const usedMemMB = useMemo(() => {
    const sum = workers.reduce((acc, w) => acc + (w.used_mem_mb ?? 0), 0);
    return sum || stats?.running_memory_mb || 0;
  }, [workers, stats]);

  function openEditNodeModal(node: WorkerNodeRecord) {
    setEditNodeTarget(node);
    setEditPoolId(node.pool_id || 'default');
    setEditStatus(node.status || 'ready');
    setEditAllocVcpus(String(node.allocated_vcpus || node.total_vcpus || 0));
    setEditAllocMemMb(String(node.allocated_mem_mb || node.total_mem_mb || 0));
    setEditAllocDiskGb(
      String(Math.round((node.allocated_disk_mb || node.total_disk_mb || 0) / 1024)),
    );
  }

  function handleSaveNodeEdit(e: React.FormEvent) {
    e.preventDefault();
    if (!editNodeTarget) return;
    const node = editNodeTarget;
    const parsedVcpus = Number(editAllocVcpus);
    const parsedMem = Number(editAllocMemMb);
    const parsedDiskGb = Number(editAllocDiskGb);
    const payload = {
      pool_id: editPoolId.trim() || 'default',
      status: editStatus,
      allocated_vcpus: Math.max(0, Number.isFinite(parsedVcpus) ? Math.round(parsedVcpus) : 0),
      allocated_mem_mb: Math.max(0, Number.isFinite(parsedMem) ? Math.round(parsedMem) : 0),
      allocated_disk_mb: Math.max(0, Number.isFinite(parsedDiskGb) ? Math.round(parsedDiskGb * 1024) : 0),
    };
    setEditNodeTarget(null);

    const toastID = toast.loading(`Updating node ${node.name}…`);
    void api
      .updateWorker(node.id, payload)
      .then(async () => {
        toast.success(`Updated node ${node.name}`, { id: toastID });
        await loadData();
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(`Update failed: ${errorMessage(err)}`, { id: toastID });
      });
  }

  function updatePolicyField<K extends keyof ClusterSchedulingPolicy>(
    field: K,
    value: ClusterSchedulingPolicy[K],
  ) {
    policyDirtyRef.current = true;
    setPolicyDirty(true);
    setPolicy((p) => ({ ...p, [field]: value }));
  }

  function updatePolicyNum(field: PolicyNumericField, value: string) {
    policyDirtyRef.current = true;
    setPolicyDirty(true);
    setPolicyNums((prev) => ({ ...prev, [field]: value }));
  }

  function resetPolicyDraft() {
    policyDirtyRef.current = false;
    setPolicyDirty(false);
    applyServerPolicy(propPolicy ?? DEFAULT_POLICY);
  }

  async function handleSavePolicy(e: React.FormEvent) {
    e.preventDefault();
    const numericFields: PolicyNumericField[] = [
      'cpu_soft_overcommit_ratio',
      'cpu_hard_overcommit_ratio',
      'cpu_share_weight_base',
      'cpu_weight',
      'memory_weight',
      'disk_weight',
      'idle_threshold_seconds',
      'host_reserved_vcpus',
      'host_reserved_memory_mb',
      'host_reserved_disk_mb',
    ];
    const parsedNums = {} as Record<PolicyNumericField, number>;
    for (const key of numericFields) {
      const raw = policyNums[key]?.trim() ?? '';
      const n = Number(raw);
      if (raw === '' || !Number.isFinite(n)) {
        toast.error(`Please enter a valid number for ${key.replace(/_/g, ' ')}`);
        return;
      }
      parsedNums[key] = n;
    }

    const payload: ClusterSchedulingPolicy = {
      ...policy,
      cpu_soft_overcommit_ratio: parsedNums.cpu_soft_overcommit_ratio,
      cpu_hard_overcommit_ratio: parsedNums.cpu_hard_overcommit_ratio,
      cpu_share_weight_base: Math.round(parsedNums.cpu_share_weight_base),
      cpu_weight: parsedNums.cpu_weight,
      memory_weight: parsedNums.memory_weight,
      disk_weight: parsedNums.disk_weight,
      idle_threshold_seconds: Math.round(parsedNums.idle_threshold_seconds),
      host_reserved_vcpus: Math.round(parsedNums.host_reserved_vcpus),
      host_reserved_memory_mb: Math.round(parsedNums.host_reserved_memory_mb),
      host_reserved_disk_mb: Math.round(parsedNums.host_reserved_disk_mb),
    };

    setSavingPolicy(true);
    const toastID = toast.loading('Saving cluster scheduling policy…');
    try {
      const saved = await api.updateSchedulingPolicy(payload);
      policyDirtyRef.current = false;
      setPolicyDirty(false);
      applyServerPolicy(saved);
      toast.success('Scheduling & load-balancer policy updated', { id: toastID });
      onRefresh?.();
    } catch (err) {
      toast.error(`Policy update failed: ${errorMessage(err)}`, { id: toastID });
    } finally {
      setSavingPolicy(false);
    }
  }

  function openMigratePoolModal(pool: WorkerPoolRecord) {
    setMigratePoolTarget(pool);
    const otherPool = pools.find((p) => p.name !== pool.name);
    setMigrateDestPool(otherPool?.name || '');
    setMigrateDestWorker('');
    setMigrateWorkersFlag(false);
  }

  function handleMigratePoolSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (!migratePoolTarget) return;
    const src = migratePoolTarget;
    const payload = {
      target_pool_id: migrateDestPool.trim() || undefined,
      target_worker_id: migrateDestWorker.trim() || undefined,
      migrate_workers: migrateWorkersFlag,
      migrate_sandboxes: true,
    };
    setMigratePoolTarget(null);

    const toastID = toast.loading(`Migrating pool "${src.name}"…`);
    void api
      .migratePool(src.name || src.id, payload)
      .then(async (res) => {
        const desc = `${res.workers_moved} worker(s) moved, ${res.sandboxes_migrated} sandbox(es) migrated${
          res.errors && res.errors.length > 0 ? ` · errors: ${res.errors.join('; ')}` : ''
        }`;
        if (res.workers_failed > 0 || res.sandboxes_failed > 0) {
          toast.warning(`Pool migration completed with warnings`, {
            id: toastID,
            description: desc,
          });
        } else {
          toast.success(`Migrated pool "${src.name}"`, {
            id: toastID,
            description: desc,
          });
        }
        await loadData();
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(`Pool migration failed: ${errorMessage(err)}`, {
          id: toastID,
        });
      });
  }

  function openMigrateWorkerModal(node: WorkerNodeRecord) {
    setMigrateWorkerTarget(node);
    setMigrateWorkerDestWorker('');
    setMigrateWorkerDestPool('');
    setMigrateWorkerCordon(true);
  }

  function handleMigrateWorkerSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (!migrateWorkerTarget) return;
    const src = migrateWorkerTarget;
    const payload = {
      target_worker_id: migrateWorkerDestWorker.trim() || undefined,
      target_pool_id: migrateWorkerDestPool.trim() || undefined,
      cordon_source: migrateWorkerCordon,
    };
    setMigrateWorkerTarget(null);

    const toastID = toast.loading(`Migrating worker "${src.name}"…`);
    void api
      .migrateWorker(src.id, payload)
      .then(async (res) => {
        const desc = `${res.sandboxes_migrated} sandbox(es) migrated${
          res.errors && res.errors.length > 0 ? ` · errors: ${res.errors.join('; ')}` : ''
        }`;
        if (res.sandboxes_failed > 0) {
          toast.warning(`Worker migration completed with warnings`, {
            id: toastID,
            description: desc,
          });
        } else {
          toast.success(`Migrated worker "${src.name}"`, {
            id: toastID,
            description: desc,
          });
        }
        await loadData();
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(`Worker migration failed: ${errorMessage(err)}`, {
          id: toastID,
        });
      });
  }

  async function handleCordonToggle(node: WorkerNodeRecord) {
    try {
      if (node.status === 'cordoned') {
        await api.uncordonWorker(node.id);
        toast.success(`Uncordoned worker ${node.name}`);
      } else {
        await api.cordonWorker(node.id);
        toast.success(`Cordoned worker ${node.name}`);
      }
      await loadData();
      onRefresh?.();
    } catch (err) {
      toast.error(errorMessage(err));
    }
  }

  async function handleDrain(node: WorkerNodeRecord) {
    try {
      await api.drainWorker(node.id);
      toast.success(`Draining worker ${node.name}`);
      await loadData();
      onRefresh?.();
    } catch (err) {
      toast.error(errorMessage(err));
    }
  }

  async function handleReconcile(node: WorkerNodeRecord) {
    try {
      await api.reconcileWorker(node.id);
      toast.success(`Reconciled worker ${node.name}`);
      await loadData();
      onRefresh?.();
    } catch (err) {
      toast.error(errorMessage(err));
    }
  }

  async function handleReconcileAll() {
    try {
      await api.reconcileAllWorkers();
      toast.success('Reconciled all cluster worker nodes');
      await loadData();
      onRefresh?.();
    } catch (err) {
      toast.error(errorMessage(err));
    }
  }

  function openInviteWizard() {
    setInviteStep(1);
    setInviteName('');
    setInvitePool('default');
    setInviteLabels('');
    setInviteReusable(false);
    setInviteMaxUses('5');
    setInviteExpiry(86400);
    setInviteRuntimes(['auto']);
    setInviteAutoProvision(false);
    setInviteControlPlaneURL('');
    setInviteAddressExpanded(false);
    setInviteAdvancedOpen(false);
    setReachability(null);
    setTailscaleStatus(null);
    setTailscaleLoading(true);
    setCreatedInvite(null);
    setInviteCmdTab('curl');
    setCopiedInviteCmd(false);
    setJoinBaseline(lastJoinedNode ?? null);
    setJoinedConfirmation(null);
    setInviteOpen(true);
    void loadInvites(true);
    void api
      .getNodeReachability()
      .then((info) => {
        setReachability(info);
        if (info.tailscale) {
          setTailscaleStatus(info.tailscale);
        }
        if (info.recommended_url) {
          setInviteControlPlaneURL(info.recommended_url);
        }
      })
      .catch(() => {
        // Non-fatal: older daemons may not expose /nodes/reachability
      })
      .finally(() => {
        setTailscaleLoading(false);
      });
  }

  function toggleInviteRuntime(rt: string) {
    if (rt === 'auto') {
      setInviteRuntimes(['auto']);
      return;
    }
    setInviteRuntimes((prev) => {
      const withoutAuto = prev.filter((x) => x !== 'auto');
      const exists = withoutAuto.includes(rt);
      const next = exists
        ? withoutAuto.filter((x) => x !== rt)
        : [...withoutAuto, rt];
      return next.length === 0 ? ['auto'] : next;
    });
  }

  async function handleCreateInvite(e: React.FormEvent) {
    e.preventDefault();
    const parsedMax = inviteReusable
      ? Math.max(0, Math.round(Number(inviteMaxUses) || 0))
      : 1;
    const req: NodeInviteCreateRequest = {
      name: inviteName.trim() || undefined,
      pool_id: invitePool || 'default',
      labels: parseLabelPairs(inviteLabels),
      runtimes: inviteRuntimes.length > 0 ? inviteRuntimes : ['auto'],
      auto_provision: inviteAutoProvision && !inviteRuntimes.includes('auto'),
      reusable: inviteReusable,
      max_uses: parsedMax,
      expires_in_seconds: inviteExpiry,
      control_plane_url: inviteControlPlaneURL.trim() || undefined,
    };

    setCreatingInvite(true);
    try {
      const resp = await api.createNodeInvite(req);
      setCreatedInvite(resp);
      setJoinBaseline(lastJoinedNode ?? null);
      setJoinedConfirmation(null);
      setInviteCmdTab('curl');
      setCopiedInviteCmd(false);
      setInviteStep(2);
      toast.success('Worker join command created');
      await loadInvites(true);
      onRefresh?.();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setCreatingInvite(false);
    }
  }

  function handleRevokeInvite(inv: NodeInviteResponse) {
    const toastID = toast.loading(`Revoking invite ${inv.token_prefix}…`);
    void api
      .revokeNodeInvite(inv.id)
      .then(async () => {
        toast.success(`Revoked invite ${inv.token_prefix}`, { id: toastID });
        await loadInvites(true);
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(errorMessage(err), { id: toastID });
      });
  }

  function handleConfirmRevokeWorker(e: React.FormEvent) {
    e.preventDefault();
    if (!revokeNodeTarget) return;
    const target = revokeNodeTarget;
    const doDecommission = rollbackUninstallHost || rollbackRemoveRecord;

    if (!doDecommission) {
      setRevokeNodeTarget(null);
      const toastID = toast.loading(`Revoking credentials for ${target.name}…`);
      void api
        .revokeWorker(target.id)
        .then(async () => {
          toast.success(`Revoked worker ${target.name}`, { id: toastID });
          await loadData();
          onRefresh?.();
        })
        .catch((err) => {
          toast.error(errorMessage(err), { id: toastID });
        });
      return;
    }

    setRollingBack(true);
    const toastID = toast.loading(`Rolling back worker ${target.name}…`);
    void api
      .decommissionWorker(target.id, {
        uninstall_host: rollbackUninstallHost,
        keep_data: rollbackKeepData,
        remove_record: rollbackRemoveRecord,
      })
      .then(async (res) => {
        setRevokeNodeTarget(null);
        const detail = res.host_uninstalled
          ? 'Host uninstalled & credentials revoked'
          : res.host_error
            ? `Revoked on master (${res.host_error})`
            : 'Revoked on control plane';
        toast.success(`Rolled back ${target.name}`, {
          id: toastID,
          description: detail,
        });
        await loadData();
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(errorMessage(err), { id: toastID });
      })
      .finally(() => {
        setRollingBack(false);
      });
  }

  async function handleGenerateToken(e: React.FormEvent) {
    e.preventDefault();
    const boundName = newTokenName.trim();
    try {
      const res = await api.createWorkerToken({
        name: boundName,
        pool_id: newTokenPool || 'default',
      });
      setGeneratedToken(res.token);
      setGeneratedTokenName(res.name ?? boundName);
      setNewTokenName('');
      toast.success('Generated mTLS worker enrollment token');
      await loadData();
      onRefresh?.();
    } catch (err) {
      toast.error(errorMessage(err));
    }
  }

  function handleCreatePool(e: React.FormEvent) {
    e.preventDefault();
    const name = newPoolName.trim();
    if (!name) return;
    setNewPoolName('');
    setCreatePoolOpen(false);

    const toastID = toast.loading(`Creating worker pool "${name}"…`);
    void api
      .createPool({ name })
      .then(async () => {
        toast.success(`Created worker pool "${name}"`, { id: toastID });
        await loadData();
      })
      .catch((err) => {
        toast.error(errorMessage(err), { id: toastID });
      });
  }

  return (
    <div className="space-y-5">
      {/* Header */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <div className="flex items-center gap-2.5">
            <h1 className="font-display text-[22px] font-medium tracking-tight text-foreground">
              Worker Nodes
            </h1>
            <span
              className={cn(
                'inline-flex items-center border px-2 py-0.5 font-mono text-[10.5px] uppercase tracking-wider',
                config?.server?.mode === 'master'
                  ? 'border-primary/40 bg-primary/10 text-primary'
                  : 'border-border bg-muted/40 text-muted-foreground',
              )}
            >
              {config?.server?.mode === 'master'
                ? 'Master (Control Plane)'
                : 'All-in-One'}
            </span>
          </div>
          <p className="text-[12px] text-muted-foreground">
            Manage worker nodes, placement pools, runtimes, and scheduling
            capacity.
          </p>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => void handleReconcileAll()}
            className="flex h-8 items-center gap-1.5 border border-border bg-background px-3 text-[12px] text-muted-foreground hover:text-foreground transition-colors"
          >
            <RotateCw className="h-3.5 w-3.5" />
            <span>Reconcile All</span>
          </button>
          <button
            type="button"
            onClick={() => setCreatePoolOpen((v) => !v)}
            className="flex h-8 items-center gap-1.5 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40 transition-colors"
          >
            <Plus className="h-3.5 w-3.5" />
            <span>New Pool</span>
          </button>
          <button
            type="button"
            onClick={openInviteWizard}
            className="flex h-8 items-center gap-1.5 bg-primary px-3 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover transition-colors"
          >
            <UserPlus className="h-3.5 w-3.5" />
            <span>Add Worker</span>
          </button>
        </div>
      </div>

      {/* Live Cluster Capacity Strip */}
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-4">
        <div className="border border-border bg-background p-3.5 space-y-1">
          <div className="flex items-center justify-between text-[11px] text-muted-foreground">
            <span>Active KVM Nodes</span>
            <Server className="h-3.5 w-3.5" />
          </div>
          <div className="font-mono text-[18px] font-medium text-foreground tabular">
            {workers.filter((w) => w.status === 'ready').length} /{' '}
            {workers.length}
          </div>
          <div className="font-mono text-[11px] text-muted-foreground">
            Pools: {pools.length || 1} configured
          </div>
        </div>

        <div className="border border-border bg-background p-3.5 space-y-1">
          <div className="flex items-center justify-between text-[11px] text-muted-foreground">
            <span>Cluster vCPU Allocation</span>
            <Cpu className="h-3.5 w-3.5" />
          </div>
          <div className="font-mono text-[18px] font-medium text-foreground tabular">
            {usedVCPUs} / {totalVCPUs} vCPU
          </div>
          <div className="h-1.5 w-full bg-muted overflow-hidden">
            <div
              className="h-full bg-primary"
              style={{
                width: `${totalVCPUs > 0 ? Math.min(100, Math.round((usedVCPUs / totalVCPUs) * 100)) : 0}%`,
              }}
            />
          </div>
        </div>

        <div className="border border-border bg-background p-3.5 space-y-1">
          <div className="flex items-center justify-between text-[11px] text-muted-foreground">
            <span>Cluster Memory Allocation</span>
            <MemoryStick className="h-3.5 w-3.5" />
          </div>
          <div className="font-mono text-[18px] font-medium text-foreground tabular">
            {formatMemory(usedMemMB)} / {formatMemory(totalMemMB)}
          </div>
          <div className="h-1.5 w-full bg-muted overflow-hidden">
            <div
              className="h-full bg-primary"
              style={{
                width: `${totalMemMB > 0 ? Math.min(100, Math.round((usedMemMB / totalMemMB) * 100)) : 0}%`,
              }}
            />
          </div>
        </div>

        <div className="border border-border bg-background p-3.5 space-y-1">
          <div className="flex items-center justify-between text-[11px] text-muted-foreground">
            <span>Running MicroVMs</span>
            <HardDrive className="h-3.5 w-3.5" />
          </div>
          <div className="font-mono text-[18px] font-medium text-foreground tabular">
            {stats?.running_vms ?? vms.filter((v) => v.status === 'running').length}{' '}
            /{' '}
            {stats?.resource_limits?.max_running_vms
              ? stats.resource_limits.max_running_vms
              : 'Unlimited'}
          </div>
          <div className="font-mono text-[11px] text-muted-foreground">
            Total provisioned: {stats?.total_vms ?? vms.length}
          </div>
        </div>
      </div>

      {/* Create Pool Drawer */}
      {createPoolOpen && (
        <form
          onSubmit={handleCreatePool}
          className="flex items-center gap-3 border border-border bg-muted/15 p-3.5"
        >
          <span className="text-[12px] font-medium text-foreground">
            New Placement Pool:
          </span>
          <input
            type="text"
            aria-label="New pool name"
            value={newPoolName}
            onChange={(e) => setNewPoolName(e.target.value)}
            placeholder="e.g. nvme-high-iops"
            required
            className="h-8 w-64 border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
          />
          <button
            type="submit"
            className="h-8 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground"
          >
            Create Pool
          </button>
          <button
            type="button"
            aria-label="Close pool form"
            onClick={() => setCreatePoolOpen(false)}
            className="text-muted-foreground hover:text-foreground"
          >
            <X className="h-4 w-4" />
          </button>
        </form>
      )}

      {/* Legacy Static Token Drawer */}
      {enrollOpen && (
        <div className="border border-border bg-muted/15 p-4 space-y-4">
          <div className="flex items-center justify-between">
            <div>
              <h2 className="text-[13.5px] font-medium text-foreground">
                Legacy Static Worker Token
              </h2>
              <p className="text-[11.5px] text-muted-foreground">
                Generate a static bootstrap token for legacy{' '}
                <code className="font-mono text-foreground">
                  compute-worker run
                </code>{' '}
                scripts. For most setups, use{' '}
                <button
                  type="button"
                  onClick={() => {
                    setEnrollOpen(false);
                    openInviteWizard();
                  }}
                  className="text-foreground underline underline-offset-2 hover:text-primary"
                >
                  Add Worker
                </button>{' '}
                instead.
              </p>
            </div>
            <button
              type="button"
              aria-label="Close legacy worker token form"
              onClick={() => setEnrollOpen(false)}
              className="text-muted-foreground hover:text-foreground"
            >
              <X className="h-4 w-4" />
            </button>
          </div>

          <form
            onSubmit={handleGenerateToken}
            className="flex flex-wrap items-end gap-3"
          >
            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Bound Worker Name (optional — leave blank for any worker)
              </label>
              <input
                type="text"
                value={newTokenName}
                onChange={(e) => setNewTokenName(e.target.value)}
                placeholder="Optional (e.g. us-east-baremetal-02)"
                className="h-8 w-56 border border-border bg-background px-2.5 font-mono text-[12px] text-foreground"
              />
            </div>
            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Target Pool
              </label>
              <select
                aria-label="Worker pool"
                value={newTokenPool}
                onChange={(e) => setNewTokenPool(e.target.value)}
                className="h-8 border border-border bg-background px-2.5 font-mono text-[12px] text-foreground"
              >
                <option value="default">default</option>
                {pools
                  .filter((p) => p.name !== 'default')
                  .map((p) => (
                    <option key={p.id} value={p.name}>
                      {p.name}
                    </option>
                  ))}
              </select>
            </div>
            <button
              type="submit"
              className="h-8 bg-primary px-3 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover"
            >
              Generate Bootstrap Token
            </button>
          </form>

          {generatedToken && (() => {
            const nameArg = generatedTokenName ? ` --name ${generatedTokenName}` : '';
            const dockerNameEnv = generatedTokenName ? ` COMPUTE_WORKER_NAME=${generatedTokenName}` : '';
            const dockerCmd = `COMPUTE_CONTROL_PLANE=${window.location.origin} COMPUTE_WORKER_TOKEN=${generatedToken}${dockerNameEnv} COMPUTE_POOL_ID=${newTokenPool} docker compose -f docker-compose.worker.yml up -d`;
            const binaryCmd = `sudo compute-worker run --control-plane ${window.location.origin} --token ${generatedToken}${nameArg} --pool ${newTokenPool}`;
            const activeCmd = enrollTab === 'docker' ? dockerCmd : binaryCmd;
            return (
              <div className="border border-primary bg-selected/60 p-3 space-y-2">
                <div className="flex flex-wrap items-center justify-between gap-2 text-[11.5px]">
                  <div className="flex items-center gap-2">
                    <span className="font-medium text-foreground">
                      Run on target KVM host:
                    </span>
                    <div className="inline-flex border border-border bg-background text-[11px]">
                      <button
                        type="button"
                        onClick={() => setEnrollTab('docker')}
                        className={cn(
                          'px-2 py-0.5 transition-colors',
                          enrollTab === 'docker'
                            ? 'bg-primary text-primary-foreground font-medium'
                            : 'text-muted-foreground hover:text-foreground',
                        )}
                      >
                        Docker Compose
                      </button>
                      <button
                        type="button"
                        onClick={() => setEnrollTab('binary')}
                        className={cn(
                          'px-2 py-0.5 transition-colors',
                          enrollTab === 'binary'
                            ? 'bg-primary text-primary-foreground font-medium'
                            : 'text-muted-foreground hover:text-foreground',
                        )}
                      >
                        Binary
                      </button>
                    </div>
                  </div>
                  <button
                    type="button"
                    onClick={() => {
                      void navigator.clipboard.writeText(activeCmd);
                      setCopiedToken(true);
                      setTimeout(() => setCopiedToken(false), 1500);
                    }}
                    className="inline-flex items-center gap-1 text-foreground hover:underline"
                  >
                    {copiedToken ? (
                      <Check className="h-3.5 w-3.5 text-success" />
                    ) : (
                      <Copy className="h-3.5 w-3.5" />
                    )}
                    <span>Copy Command</span>
                  </button>
                </div>
                <pre className="overflow-x-auto bg-[#0a0a0b] p-2.5 font-mono text-[11.5px] text-[#f5f5f4]">
                  {activeCmd}
                </pre>
              </div>
            );
          })()}

          {tokens.length > 0 && (
            <div className="space-y-1.5">
              <div className="text-[11px] font-medium text-muted-foreground">
                Active Enrollment Tokens ({tokens.length})
              </div>
              <div className="divide-y divide-border border border-border bg-background font-mono text-[11px]">
                {tokens.map((t) => {
                  const tokenIdentifier = t.id || t.token;
                  return (
                    <div
                      key={tokenIdentifier}
                      className="flex items-center justify-between px-3 py-1.5"
                    >
                      <div className="flex items-center gap-3">
                        <span className="text-foreground">
                          {t.prefix || t.token.slice(0, 12)}…
                        </span>
                        <span className="text-muted-foreground">
                          pool:{t.pool_id}
                        </span>
                      </div>
                      <button
                        type="button"
                        onClick={() => {
                          void api
                            .deleteWorkerToken(tokenIdentifier)
                            .then(() => {
                              toast.success('Revoked worker token');
                              void loadData();
                              onRefresh?.();
                            })
                            .catch((err) => toast.error(errorMessage(err)));
                        }}
                        className="text-muted-foreground hover:text-destructive"
                      >
                        Revoke
                      </button>
                    </div>
                  );
                })}
              </div>
            </div>
          )}
        </div>
      )}

      {/* Filter Bar */}
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative w-64">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
          <input
            type="text"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder="Filter by hostname, ID, IP, pool…"
            className="h-8 w-full border border-border bg-background pl-8 pr-3 text-[12px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
          />
        </div>

        <div className="inline-flex border border-border bg-background h-8 text-[12px]">
          <button
            type="button"
            onClick={() => setPoolFilter('all')}
            className={cn(
              'px-3 transition-colors',
              poolFilter === 'all'
                ? 'compute-selected font-medium'
                : 'text-muted-foreground hover:text-foreground',
            )}
          >
            All Pools
          </button>
          {pools.map((p) => (
            <button
              key={p.id}
              type="button"
              onClick={() => setPoolFilter(p.name)}
              className={cn(
                'border-l border-border px-3 transition-colors',
                poolFilter === p.name
                  ? 'compute-selected font-medium'
                  : 'text-muted-foreground hover:text-foreground',
              )}
            >
              {p.name}
            </button>
          ))}
        </div>
      </div>

      {/* Worker Nodes Table */}
      <div className="border border-border bg-background overflow-x-auto">
        <table className="w-full border-collapse text-left text-[12px]">
          <thead>
            <tr className="border-b border-border bg-muted/30 text-[11.5px] text-muted-foreground">
              <th className="py-2.5 px-3 font-normal">Node / ID</th>
              <th className="py-2.5 px-3 font-normal">Pool / Role</th>
              <th className="py-2.5 px-3 font-normal">Status</th>
              <th className="py-2.5 px-3 font-normal">Runtimes</th>
              <th className="py-2.5 px-3 font-normal">Underlay IP / Arch</th>
              <th className="py-2.5 px-3 font-normal">
                Physical / Allocated / Used
              </th>
              <th className="py-2.5 px-3 font-normal">VMM / Agent</th>
              <th className="py-2.5 px-3 font-normal">Last Heartbeat</th>
              <th className="py-2.5 px-3 text-right font-normal">Actions</th>
            </tr>
          </thead>

          {filteredWorkers.length === 0 ? (
            <tbody>
              <tr>
                <td
                  colSpan={9}
                  className="py-16 text-center text-muted-foreground"
                >
                  {loading
                    ? 'Querying cluster worker registry…'
                    : 'No worker nodes match the current filter.'}
                </td>
              </tr>
            </tbody>
          ) : (
            <tbody className="divide-y divide-border font-mono text-[11.5px]">
              {filteredWorkers.map((node) => {
                const isCordoned = node.status === 'cordoned';
                const isDraining = node.status === 'draining';
                const nodeSandboxes = sandboxesByWorker[node.id] || [];
                const isExpanded = !!expandedNodeIds[node.id];

                const physVcpu = node.physical_vcpus || node.total_vcpus || 0;
                const allocVcpu = node.allocated_vcpus || node.total_vcpus || 0;
                const usedVcpu = node.used_vcpus ?? 0;

                const physMem = node.physical_mem_mb || node.total_mem_mb || 0;
                const allocMem = node.allocated_mem_mb || node.total_mem_mb || 0;
                const usedMem = node.used_mem_mb ?? 0;
                const availMem =
                  node.available_mem_mb ?? Math.max(0, allocMem - usedMem);

                const physDiskGb = Math.round(
                  (node.physical_disk_mb || node.total_disk_mb || 0) / 1024,
                );
                const allocDiskGb = Math.round(
                  (node.allocated_disk_mb || node.total_disk_mb || 0) / 1024,
                );
                const usedDiskGb = Math.round((node.used_disk_mb ?? 0) / 1024);
                const availDiskGb =
                  node.available_disk_mb !== undefined
                    ? Math.round(node.available_disk_mb / 1024)
                    : Math.max(0, allocDiskGb - usedDiskGb);

                return (
                  <Fragment key={node.id}>
                    <tr className="hover:bg-muted/30">
                      <td className="py-3 px-3">
                        <div className="flex items-start gap-1.5">
                          <button
                            type="button"
                            onClick={() =>
                              setExpandedNodeIds((prev) => ({
                                ...prev,
                                [node.id]: !prev[node.id],
                              }))
                            }
                            aria-label={`Toggle sandboxes for ${node.name}`}
                            className="mt-0.5 text-muted-foreground hover:text-foreground"
                          >
                            {isExpanded ? (
                              <ChevronDown className="h-3.5 w-3.5" />
                            ) : (
                              <ChevronRight className="h-3.5 w-3.5" />
                            )}
                          </button>
                          <div>
                            <div className="font-sans font-medium text-foreground">
                              {node.name}
                            </div>
                            <div className="text-[10.5px] text-muted-foreground">
                              {node.id} · {nodeSandboxes.length} sandbox
                              {nodeSandboxes.length === 1 ? '' : 'es'} (
                              {node.running_vms ??
                                nodeSandboxes.filter(
                                  (v) => v.status === 'running',
                                ).length}{' '}
                              running)
                            </div>
                          </div>
                        </div>
                      </td>
                      <td className="py-3 px-3">
                        <span className="border border-border bg-muted/30 px-1.5 py-0.5 text-foreground">
                          {node.pool_id}
                        </span>
                        <div className="mt-0.5 text-[10.5px] text-muted-foreground">
                          {node.role}
                        </div>
                      </td>
                      <td className="py-3 px-3">
                        <span
                          className={cn(
                            'inline-flex items-center gap-1.5 border px-2 py-0.5 text-[10.5px] uppercase',
                            node.status === 'ready' &&
                              'border-success/40 bg-success/10 text-success',
                            isCordoned &&
                              'border-destructive/40 bg-destructive/10 text-destructive',
                            isDraining &&
                              'border-warning/40 bg-warning/10 text-warning',
                          )}
                        >
                          <span
                            className={cn(
                              'h-1.5 w-1.5',
                              node.status === 'ready' && 'bg-success',
                              isCordoned && 'bg-destructive',
                              isDraining && 'bg-warning',
                            )}
                          />
                          {node.status}
                        </span>
                      </td>
                      <td className="py-3 px-3">
                        <RuntimeCapabilityPills
                          runtimes={parseWorkerRuntimes(node)}
                        />
                      </td>
                      <td className="py-3 px-3">
                        <div className="text-foreground">
                          {node.underlay_ip || '127.0.0.1'}
                        </div>
                        <div className="text-[10.5px] text-muted-foreground">
                          {node.arch || 'amd64'}
                        </div>
                      </td>
                      <td className="py-3 px-3 tabular">
                        <div className="text-foreground">
                          {usedVcpu}/{allocVcpu} vCPU (phys {physVcpu}) ·{' '}
                          {formatMemory(usedMem)}/{formatMemory(allocMem)} (phys{' '}
                          {formatMemory(physMem)})
                        </div>
                        <div className="text-[10.5px] text-muted-foreground">
                          Avail: {formatMemory(availMem)} RAM · Disk:{' '}
                          {usedDiskGb}/{allocDiskGb} GB (phys {physDiskGb} GB,
                          avail {availDiskGb} GB)
                        </div>
                      </td>
                      <td className="py-3 px-3">
                        <div className="text-foreground">
                          FC {node.fc_version || '—'}
                        </div>
                        <div className="text-[10.5px] text-muted-foreground">
                          Agent {node.agent_version || '—'}
                        </div>
                      </td>
                      <td className="py-3 px-3 text-muted-foreground">
                        {node.last_heartbeat
                          ? formatRelativeTime(node.last_heartbeat)
                          : 'live'}
                      </td>
                      <td className="py-3 px-3 text-right">
                        <div className="inline-flex items-center gap-1">
                          {isAdmin && (
                            <button
                              type="button"
                              onClick={() => openEditNodeModal(node)}
                              title="Edit Node Allocation & Pool"
                              className="inline-flex items-center gap-1 border border-border bg-background px-2 py-1 text-[11px] text-foreground hover:border-primary"
                            >
                              <Edit3 className="h-3 w-3" />
                              <span>Edit</span>
                            </button>
                          )}
                          <button
                            type="button"
                            onClick={() => void handleCordonToggle(node)}
                            className="border border-border bg-background px-2 py-1 text-[11px] text-foreground hover:border-primary"
                          >
                            {isCordoned ? 'Uncordon' : 'Cordon'}
                          </button>
                          <button
                            type="button"
                            onClick={() => void handleDrain(node)}
                            disabled={isDraining}
                            className="border border-border bg-background px-2 py-1 text-[11px] text-muted-foreground hover:text-foreground disabled:opacity-40"
                          >
                            Drain
                          </button>
                          {isAdmin && (
                            <button
                              type="button"
                              onClick={() => openMigrateWorkerModal(node)}
                              title="Migrate Sandboxes Off Worker"
                              className="inline-flex items-center gap-1 border border-border bg-background px-2 py-1 text-[11px] text-foreground hover:border-primary"
                            >
                              <ArrowRightLeft className="h-3 w-3" />
                              <span>Migrate</span>
                            </button>
                          )}
                          {node.id !== 'nod_host_local' && isAdmin && (
                            <>
                              <button
                                type="button"
                                onClick={() => setShellNodeTarget(node)}
                                disabled={node.status === 'offline'}
                                title="Open Worker Host Shell"
                                className="inline-flex items-center gap-1 border border-border bg-background px-2 py-1 text-[11px] text-foreground hover:border-primary disabled:opacity-40"
                              >
                                <Terminal className="h-3 w-3" />
                                <span>Shell</span>
                              </button>
                              <button
                                type="button"
                                onClick={() => setProvisionNodeTarget(node)}
                                title="Setup Runtimes & Desired-State Profile"
                                className="inline-flex items-center gap-1 border border-border bg-background px-2 py-1 text-[11px] text-foreground hover:border-primary"
                              >
                                <Wrench className="h-3 w-3" />
                                <span>Setup</span>
                              </button>
                            </>
                          )}
                          <button
                            type="button"
                            onClick={() => void handleReconcile(node)}
                            title="Reconcile Node"
                            className="border border-border bg-background p-1 text-muted-foreground hover:text-foreground"
                          >
                            <RotateCw className="h-3.5 w-3.5" />
                          </button>
                          {node.id !== 'nod_host_local' && isAdmin && (
                            <button
                              type="button"
                              onClick={() => {
                                setRollbackUninstallHost(node.status !== 'offline');
                                setRollbackKeepData(false);
                                setRollbackRemoveRecord(false);
                                setRevokeNodeTarget(node);
                              }}
                              title="Revoke or Roll Back Worker"
                              className="inline-flex items-center gap-1 border border-border bg-background px-2 py-1 text-[11px] text-muted-foreground hover:border-destructive hover:text-destructive"
                            >
                              <Ban className="h-3 w-3" />
                              <span>Revoke</span>
                            </button>
                          )}
                          {node.id !== 'nod_host_local' && (
                            <button
                              type="button"
                              onClick={() => {
                                void api
                                  .deleteWorker(node.id)
                                  .then(() => {
                                    toast.success(`Removed worker ${node.name}`);
                                    void loadData();
                                  })
                                  .catch((err) => toast.error(errorMessage(err)));
                              }}
                              title="Remove Worker"
                              className="border border-border bg-background p-1 text-muted-foreground hover:text-destructive"
                            >
                              <Trash2 className="h-3.5 w-3.5" />
                            </button>
                          )}
                        </div>
                      </td>
                    </tr>
                    {isExpanded && (
                      <tr key={`${node.id}-sandboxes`} className="bg-muted/15">
                        <td colSpan={9} className="px-6 py-3">
                          <div className="text-[11px] font-sans font-medium text-muted-foreground mb-2">
                            Sandboxes on {node.name} ({nodeSandboxes.length})
                          </div>
                          {nodeSandboxes.length === 0 ? (
                            <div className="text-[11px] font-sans text-muted-foreground">
                              No sandboxes scheduled on this worker node.
                            </div>
                          ) : (
                            <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-2">
                              {nodeSandboxes.map((vm) => (
                                <div
                                  key={vm.id}
                                  className="border border-border bg-background px-2.5 py-2 flex items-center justify-between gap-2 text-[11px]"
                                >
                                  <div className="min-w-0">
                                    <div className="font-sans font-medium text-foreground truncate">
                                      {vm.name || vm.id}
                                    </div>
                                    <div className="text-[10px] text-muted-foreground truncate">
                                      {vm.id} · {vm.vcpus} vCPU ·{' '}
                                      {formatMemory(vm.memory_mb)}
                                      {vm.pool_id ? ` · pool:${vm.pool_id}` : ''}
                                    </div>
                                  </div>
                                  <div className="flex items-center gap-1 shrink-0">
                                    {vm.auto_hibernated && (
                                      <span
                                        title={
                                          vm.hibernate_reason ||
                                          'Auto-hibernated to SSD'
                                        }
                                        className="border border-warning/40 bg-warning/10 px-1.5 py-0.5 text-[9.5px] uppercase text-warning"
                                      >
                                        SSD Hibernated
                                      </span>
                                    )}
                                    <span className="border border-border bg-muted/30 px-1.5 py-0.5 text-[10px] uppercase text-foreground">
                                      {vm.status}
                                    </span>
                                  </div>
                                </div>
                              ))}
                            </div>
                          )}
                        </td>
                      </tr>
                    )}
                  </Fragment>
                );
              })}
            </tbody>
          )}
        </table>
      </div>

      {/* Active Node Invites */}
      {isAdmin && invites.length > 0 && (
        <div className="space-y-3 pt-2" aria-label="Active Node Invites">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h2 className="text-[15px] font-medium text-foreground">
                Active Node Invites
              </h2>
              <p className="text-[12px] text-muted-foreground">
                Short-lived join tokens stored hashed on the control plane.
              </p>
            </div>
            <span className="border border-border bg-muted/30 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
              {invites.length} invite{invites.length === 1 ? '' : 's'}
            </span>
          </div>

          <div className="border border-border bg-background overflow-x-auto">
            <table className="w-full border-collapse text-left text-[12px]">
              <thead>
                <tr className="border-b border-border bg-muted/30 text-[11.5px] text-muted-foreground">
                  <th className="py-2 px-3 font-normal">Prefix / Name</th>
                  <th className="py-2 px-3 font-normal">Pool</th>
                  <th className="py-2 px-3 font-normal">Runtimes</th>
                  <th className="py-2 px-3 font-normal">Uses</th>
                  <th className="py-2 px-3 font-normal">Expires</th>
                  <th className="py-2 px-3 font-normal">Status</th>
                  <th className="py-2 px-3 text-right font-normal">Actions</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border font-mono text-[11.5px]">
                {invites.map((inv) => {
                  const st = inviteStatus(inv);
                  const usesLabel = inv.reusable
                    ? `${inv.use_count}/${inv.max_uses > 0 ? inv.max_uses : '∞'}`
                    : `${inv.use_count}/1`;
                  return (
                    <tr key={inv.id} className="hover:bg-muted/30">
                      <td className="py-2 px-3">
                        <div className="text-foreground">{inv.token_prefix}</div>
                        {inv.name && (
                          <div className="font-sans text-[10.5px] text-muted-foreground">
                            {inv.name}
                          </div>
                        )}
                      </td>
                      <td className="py-2 px-3 text-foreground">{inv.pool_id}</td>
                      <td className="py-2 px-3 text-muted-foreground">
                        {inv.runtimes && inv.runtimes.length > 0
                          ? inv.runtimes.join(', ')
                          : 'auto'}
                      </td>
                      <td className="py-2 px-3 tabular text-foreground">
                        {usesLabel}
                      </td>
                      <td
                        className="py-2 px-3 text-muted-foreground"
                        title={
                          inv.expires_at
                            ? new Date(inv.expires_at * 1000).toLocaleString()
                            : undefined
                        }
                      >
                        {formatUnixExpiry(inv.expires_at)}
                      </td>
                      <td className="py-2 px-3">
                        <span
                          className={cn(
                            'inline-flex items-center border px-1.5 py-0.5 text-[10px] uppercase',
                            st.tone === 'active' &&
                              'border-success/40 bg-success/10 text-success',
                            st.tone === 'revoked' &&
                              'border-destructive/40 bg-destructive/10 text-destructive',
                            (st.tone === 'expired' || st.tone === 'exhausted') &&
                              'border-border bg-muted/30 text-muted-foreground',
                          )}
                        >
                          {st.label}
                        </span>
                      </td>
                      <td className="py-2 px-3 text-right">
                        <button
                          type="button"
                          disabled={Boolean(inv.revoked_at)}
                          onClick={() => handleRevokeInvite(inv)}
                          className="border border-border bg-background px-2 py-0.5 text-[11px] text-muted-foreground hover:border-destructive hover:text-destructive disabled:opacity-40"
                        >
                          Revoke
                        </button>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {/* Pools & Pool Migration */}
      <div className="space-y-3 pt-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="text-[15px] font-medium text-foreground">
              Pools &amp; Pool Migration
            </h2>
            <p className="text-[12px] text-muted-foreground">
              Placement pools grouping worker nodes and sandboxes. Migrate
              workers or sandboxes across pools.
            </p>
          </div>
          <span className="border border-border bg-muted/30 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
            {pools.length} pool{pools.length === 1 ? '' : 's'}
          </span>
        </div>

        <div className="border border-border bg-background overflow-x-auto">
          <table className="w-full border-collapse text-left text-[12px]">
            <thead>
              <tr className="border-b border-border bg-muted/30 text-[11.5px] text-muted-foreground">
                <th className="py-2 px-3 font-normal">Pool</th>
                <th className="py-2 px-3 font-normal">Workers</th>
                <th className="py-2 px-3 font-normal">Sandboxes</th>
                <th className="py-2 px-3 font-normal">Allocated Capacity</th>
                <th className="py-2 px-3 text-right font-normal">Actions</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-border font-mono text-[11.5px]">
              {(pools.length > 0
                ? pools
                : [
                    {
                      id: 'default',
                      name: 'default',
                      labels_json: '{}',
                      policy_json: '{}',
                      created_at: '',
                      updated_at: '',
                    },
                  ]
              ).map((pool) => {
                const poolWorkers = workers.filter(
                  (w) => w.pool_id === pool.name || w.pool_id === pool.id,
                );
                const poolVms = vms.filter(
                  (v) =>
                    v.pool_id === pool.name ||
                    v.pool_id === pool.id ||
                    poolWorkers.some((w) => w.id === v.worker_id),
                );
                const poolVcpus = poolWorkers.reduce(
                  (acc, w) => acc + (w.allocated_vcpus || w.total_vcpus || 0),
                  0,
                );
                const poolMemMb = poolWorkers.reduce(
                  (acc, w) => acc + (w.allocated_mem_mb || w.total_mem_mb || 0),
                  0,
                );
                return (
                  <tr key={pool.id || pool.name} className="hover:bg-muted/30">
                    <td className="py-2.5 px-3 font-sans font-medium text-foreground">
                      {pool.name}
                    </td>
                    <td className="py-2.5 px-3 tabular text-foreground">
                      {poolWorkers.length}
                    </td>
                    <td className="py-2.5 px-3 tabular text-foreground">
                      {poolVms.length}
                    </td>
                    <td className="py-2.5 px-3 tabular text-muted-foreground">
                      {poolVcpus} vCPU · {formatMemory(poolMemMb)}
                    </td>
                    <td className="py-2.5 px-3 text-right">
                      {isAdmin && (
                        <button
                          type="button"
                          onClick={() => openMigratePoolModal(pool)}
                          className="inline-flex items-center gap-1 border border-border bg-background px-2.5 py-1 text-[11px] text-foreground hover:border-primary"
                        >
                          <ArrowRightLeft className="h-3 w-3" />
                          <span>Migrate Pool</span>
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </div>

      {/* Cluster Load Balancer & Resource Policy */}
      <div className="space-y-3 pt-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <Scale className="h-4 w-4 text-primary" />
            <div>
              <h2 className="text-[15px] font-medium text-foreground">
                Cluster Load Balancer &amp; Resource Policy
              </h2>
              <p className="text-[12px] text-muted-foreground">
                Placement scoring weights, CPU soft/hard overcommit, memory
                guarantees, SSD auto-hibernation, and reserved host headroom.
              </p>
            </div>
          </div>
          <div className="flex items-center gap-2">
            {policyDirty && (
              <span className="border border-amber-500/40 bg-amber-500/10 px-2 py-0.5 font-mono text-[11px] text-amber-400">
                unsaved changes
              </span>
            )}
            <span className="border border-border bg-muted/30 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
              strategy:{policy.strategy}
            </span>
          </div>
        </div>

        <form
          onSubmit={(e) => void handleSavePolicy(e)}
          className="border border-border bg-background p-4 space-y-4"
        >
          <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-3 text-[12px]">
            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Placement Strategy
              </label>
              <select
                aria-label="Placement Strategy"
                disabled={!isAdmin}
                value={policy.strategy}
                onChange={(e) =>
                  updatePolicyField(
                    'strategy',
                    e.target.value as ClusterSchedulingPolicy['strategy'],
                  )
                }
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none disabled:opacity-60"
              >
                <option value="least_loaded">least_loaded</option>
                <option value="round_robin">round_robin</option>
                <option value="bin_pack">bin_pack</option>
                <option value="spread">spread</option>
              </select>
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                CPU Soft Overcommit Ratio
              </label>
              <input
                type="number"
                aria-label="CPU Soft Overcommit Ratio"
                step="0.1"
                min="1"
                disabled={!isAdmin}
                value={policyNums.cpu_soft_overcommit_ratio}
                onChange={(e) =>
                  updatePolicyNum('cpu_soft_overcommit_ratio', e.target.value)
                }
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                CPU Hard Overcommit Ratio
              </label>
              <input
                type="number"
                aria-label="CPU Hard Overcommit Ratio"
                step="0.1"
                min="1"
                disabled={!isAdmin}
                value={policyNums.cpu_hard_overcommit_ratio}
                onChange={(e) =>
                  updatePolicyNum('cpu_hard_overcommit_ratio', e.target.value)
                }
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                CPU Share Weight Base
              </label>
              <input
                type="number"
                aria-label="CPU Share Weight Base"
                min="1"
                disabled={!isAdmin}
                value={policyNums.cpu_share_weight_base}
                onChange={(e) =>
                  updatePolicyNum('cpu_share_weight_base', e.target.value)
                }
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                CPU Weight
              </label>
              <input
                type="number"
                aria-label="CPU Weight"
                step="0.05"
                min="0"
                disabled={!isAdmin}
                value={policyNums.cpu_weight}
                onChange={(e) => updatePolicyNum('cpu_weight', e.target.value)}
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Memory Weight
              </label>
              <input
                type="number"
                aria-label="Memory Weight"
                step="0.05"
                min="0"
                disabled={!isAdmin}
                value={policyNums.memory_weight}
                onChange={(e) => updatePolicyNum('memory_weight', e.target.value)}
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Disk Weight
              </label>
              <input
                type="number"
                aria-label="Disk Weight"
                step="0.05"
                min="0"
                disabled={!isAdmin}
                value={policyNums.disk_weight}
                onChange={(e) => updatePolicyNum('disk_weight', e.target.value)}
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Idle Hibernate Threshold (sec)
              </label>
              <input
                type="number"
                aria-label="Idle Hibernate Threshold (sec)"
                min="0"
                disabled={!isAdmin}
                value={policyNums.idle_threshold_seconds}
                onChange={(e) =>
                  updatePolicyNum('idle_threshold_seconds', e.target.value)
                }
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Host Reserved vCPUs
              </label>
              <input
                type="number"
                aria-label="Host Reserved vCPUs"
                min="0"
                disabled={!isAdmin}
                value={policyNums.host_reserved_vcpus}
                onChange={(e) =>
                  updatePolicyNum('host_reserved_vcpus', e.target.value)
                }
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Host Reserved Memory (MB)
              </label>
              <input
                type="number"
                aria-label="Host Reserved Memory (MB)"
                min="0"
                disabled={!isAdmin}
                value={policyNums.host_reserved_memory_mb}
                onChange={(e) =>
                  updatePolicyNum('host_reserved_memory_mb', e.target.value)
                }
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>

            <div>
              <label className="block text-[11px] text-muted-foreground mb-1">
                Host Reserved Disk (MB)
              </label>
              <input
                type="number"
                aria-label="Host Reserved Disk (MB)"
                min="0"
                disabled={!isAdmin}
                value={policyNums.host_reserved_disk_mb}
                onChange={(e) =>
                  updatePolicyNum('host_reserved_disk_mb', e.target.value)
                }
                className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none disabled:opacity-60"
              />
            </div>
          </div>

          <div className="flex flex-wrap items-center justify-between gap-3 border-t border-border pt-3">
            <div className="flex flex-wrap items-center gap-4 text-[12px]">
              <label className="inline-flex items-center gap-2 text-foreground">
                <input
                  type="checkbox"
                  disabled={!isAdmin}
                  checked={policy.memory_hard_guarantee}
                  onChange={(e) =>
                    updatePolicyField('memory_hard_guarantee', e.target.checked)
                  }
                  className="accent-primary"
                />
                <span>Memory Hard Guarantee</span>
              </label>
              <label className="inline-flex items-center gap-2 text-foreground">
                <input
                  type="checkbox"
                  disabled={!isAdmin}
                  checked={policy.idle_ram_snapshot_enabled}
                  onChange={(e) =>
                    updatePolicyField(
                      'idle_ram_snapshot_enabled',
                      e.target.checked,
                    )
                  }
                  className="accent-primary"
                />
                <span>Idle RAM → SSD Hibernation</span>
              </label>
              <label className="inline-flex items-center gap-2 text-foreground">
                <input
                  type="checkbox"
                  disabled={!isAdmin}
                  checked={policy.auto_reclaim_on_pressure}
                  onChange={(e) =>
                    updatePolicyField(
                      'auto_reclaim_on_pressure',
                      e.target.checked,
                    )
                  }
                  className="accent-primary"
                />
                <span>Auto Reclaim on Pressure</span>
              </label>
              <label className="inline-flex items-center gap-2 text-foreground">
                <input
                  type="checkbox"
                  disabled={!isAdmin}
                  checked={policy.disk_hard_enforcement}
                  onChange={(e) =>
                    updatePolicyField('disk_hard_enforcement', e.target.checked)
                  }
                  className="accent-primary"
                />
                <span>Disk Hard Enforcement</span>
              </label>
            </div>

            {isAdmin && (
              <div className="flex items-center gap-2">
                {policyDirty && (
                  <button
                    type="button"
                    onClick={resetPolicyDraft}
                    disabled={savingPolicy}
                    className="h-8 border border-border bg-background px-3 text-[12px] text-muted-foreground hover:text-foreground disabled:opacity-50"
                  >
                    Discard
                  </button>
                )}
                <button
                  type="submit"
                  disabled={savingPolicy}
                  className="h-8 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground disabled:opacity-50"
                >
                  {savingPolicy ? 'Saving…' : 'Save Policy'}
                </button>
              </div>
            )}
          </div>
        </form>
      </div>

      {/* Quotas & Resource Limits (moved from Organization & Quotas) */}
      <div className="space-y-3 pt-2">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="text-[15px] font-medium text-foreground">
              Quotas &amp; Resource Limits
            </h2>
            <p className="text-[12px] text-muted-foreground">
              Cluster and tenant resource allocation, storage usage, and
              control-plane guardrails.
            </p>
          </div>
          <span className="border border-border bg-muted/30 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
            Default VM: {config?.defaults?.vcpus ?? 2} vCPU ·{' '}
            {formatMemory(config?.defaults?.memory_mb ?? 2048)}
          </span>
        </div>

        {(() => {
          const runningVMs =
            stats?.running_vms ??
            vms.filter((v) => v.status === 'running').length;
          const totalVMs = stats?.total_vms ?? vms.length;
          const snapshottedCount =
            stats?.snapshotted_vms ??
            vms.filter((v) => v.status === 'paused').length;
          const volumeGB = volumes.reduce(
            (acc, v) => acc + (v.size_gb || 0),
            0,
          );
          const allocatedVcpus = vms.reduce(
            (acc, v) => acc + (v.vcpus || 0),
            0,
          );
          const allocatedRamMB = vms.reduce(
            (acc, v) => acc + (v.memory_mb || 0),
            0,
          );
          const allocatedDiskGB = Math.round(
            vms.reduce((acc, v) => acc + (v.disk_mb || 20480), 0) / 1024,
          );
          const runningVcpus =
            stats?.running_vcpus ??
            vms
              .filter((v) => v.status === 'running')
              .reduce((acc, v) => acc + (v.vcpus || 0), 0);
          const limits = config?.resources ?? stats?.resource_limits;

          return (
            <div className="grid grid-cols-1 md:grid-cols-3 border border-border bg-background divide-y md:divide-y-0 md:divide-x divide-border">
              <div className="p-4 space-y-1">
                <div className="text-xs text-muted-foreground">
                  Allocated Compute &amp; Memory
                </div>
                <div className="font-display text-xl font-medium text-foreground tabular">
                  {allocatedVcpus} vCPU · {formatMemory(allocatedRamMB)}
                </div>
                <div className="font-mono text-[11px] text-muted-foreground">
                  {runningVMs} running ({runningVcpus} vCPU active) / {totalVMs}{' '}
                  total sandboxes
                </div>
              </div>

              <div className="p-4 space-y-1">
                <div className="text-xs text-muted-foreground">
                  Provisioned Storage &amp; Saved State
                </div>
                <div className="font-display text-xl font-medium text-foreground tabular">
                  {allocatedDiskGB + volumeGB} GB
                </div>
                <div className="font-mono text-[11px] text-muted-foreground">
                  {allocatedDiskGB} GB sandbox disks · {volumeGB} GB volumes (
                  {volumes.length}) · {snapshottedCount}{' '}
                  {snapshottedCount === 1 ? 'paused state' : 'paused states'}
                </div>
              </div>

              <div className="p-4 space-y-1">
                <div className="text-xs text-muted-foreground">
                  Host Resource Guardrails
                </div>
                <div className="font-display text-xl font-medium text-foreground tabular">
                  {limits?.max_total_vcpus && limits.max_total_vcpus > 0
                    ? `${limits.max_total_vcpus} vCPU`
                    : 'Unlimited vCPU'}
                </div>
                <div className="font-mono text-[11px] text-success">
                  Max RAM:{' '}
                  {limits?.max_total_memory_mb &&
                  limits.max_total_memory_mb > 0
                    ? formatMemory(limits.max_total_memory_mb)
                    : 'Unlimited'}{' '}
                  · Max VMs:{' '}
                  {limits?.max_running_vms && limits.max_running_vms > 0
                    ? limits.max_running_vms
                    : 'Unlimited'}
                </div>
                <div className="font-mono text-[10.5px] text-muted-foreground">
                  Max Disk:{' '}
                  {limits?.max_total_disk_mb && limits.max_total_disk_mb > 0
                    ? `${Math.round(limits.max_total_disk_mb / 1024)} GB`
                    : 'Unlimited'}{' '}
                  · Min Free Disk:{' '}
                  {limits?.min_free_disk_space_mb &&
                  limits.min_free_disk_space_mb > 0
                    ? `${Math.round(limits.min_free_disk_space_mb / 1024)} GB`
                    : 'Default'}
                </div>
              </div>
            </div>
          );
        })()}
      </div>

      {/* Add Worker Wizard Dialog */}
      {inviteOpen && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4"
          role="dialog"
          aria-modal="true"
          aria-label="Add Worker"
        >
          <div className="w-full max-w-2xl max-h-[90vh] overflow-y-auto border border-border bg-background p-5 space-y-4">
            <div className="flex items-start justify-between border-b border-border pb-3">
              <div>
                <div className="flex items-center gap-2">
                  <h3 className="text-[15px] font-medium text-foreground">
                    Add Worker
                  </h3>
                  <span className="border border-border bg-muted/30 px-1.5 py-0.5 font-mono text-[10px] uppercase text-muted-foreground">
                    Step {inviteStep} of 2
                  </span>
                </div>
                <p className="text-[11.5px] text-muted-foreground mt-0.5">
                  {inviteStep === 1
                    ? 'Generate a short-lived join command to connect a Firecracker, QEMU, or Podman worker node.'
                    : 'Run the command below on your target machine. Connection status updates live.'}
                </p>
              </div>
              <button
                type="button"
                aria-label="Close add worker dialog"
                onClick={() => setInviteOpen(false)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            {inviteStep === 1 ? (
              (() => {
                const fallbackOrigin =
                  typeof window !== 'undefined' ? window.location.origin : '';
                const effectiveURL = (
                  inviteControlPlaneURL ||
                  reachability?.recommended_url ||
                  fallbackOrigin
                )
                  .trim()
                  .replace(/\/+$/, '');
                const urlIsLoopback = effectiveURL
                  ? isLoopbackURL(effectiveURL)
                  : Boolean(reachability?.loopback_only);
                const needsAddressAttention =
                  !tailscaleLoading &&
                  (Boolean(reachability?.warning) ||
                    (Boolean(reachability?.loopback_only) &&
                      !tailscaleStatus?.serve_active &&
                      urlIsLoopback) ||
                    urlIsLoopback);
                const advancedSummary = formatAdvancedOptionsSummary({
                  runtimes: inviteRuntimes,
                  autoProvision: inviteAutoProvision,
                  reusable: inviteReusable,
                  maxUses: inviteMaxUses,
                  expirySeconds: inviteExpiry,
                  labels: inviteLabels,
                });

                const addressEditor = (
                  <div className="space-y-3">
                    <TailscaleServePanel
                      status={tailscaleStatus}
                      loading={tailscaleLoading}
                      compact
                      selectedURL={inviteControlPlaneURL}
                      listenAddr={reachability?.listen_addr}
                      loopbackOnly={reachability?.loopback_only}
                      onSelectURL={(url) => setInviteControlPlaneURL(url)}
                      onStatusChange={(next) => {
                        setTailscaleStatus(next);
                        void api
                          .getNodeReachability()
                          .then((info) => {
                            setReachability(info);
                            if (next.serve_active && next.serve_url) {
                              setInviteControlPlaneURL(next.serve_url);
                            } else if (info.recommended_url) {
                              setInviteControlPlaneURL(info.recommended_url);
                            }
                          })
                          .catch(() => {});
                      }}
                    />

                    <div>
                      <label className="block text-[11px] text-muted-foreground mb-1">
                        Control Plane Address (URL remote workers will connect
                        to)
                      </label>
                      <input
                        type="text"
                        aria-label="Control plane address"
                        value={inviteControlPlaneURL}
                        onChange={(e) =>
                          setInviteControlPlaneURL(e.target.value)
                        }
                        placeholder="e.g. https://compute.tailnet.ts.net or http://192.168.1.50:18080"
                        className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                      />
                      {reachability?.candidate_urls &&
                        reachability.candidate_urls.length > 0 && (
                          <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                            <span className="text-[10.5px] text-muted-foreground">
                              Detected:
                            </span>
                            {reachability.candidate_urls.map((cand) => {
                              const active =
                                inviteControlPlaneURL
                                  .trim()
                                  .replace(/\/+$/, '') === cand;
                              return (
                                <button
                                  key={cand}
                                  type="button"
                                  onClick={() => setInviteControlPlaneURL(cand)}
                                  className={cn(
                                    'border px-2 py-0.5 font-mono text-[10.5px] transition-colors',
                                    active
                                      ? 'border-primary bg-primary/10 text-foreground font-medium'
                                      : 'border-border bg-background text-muted-foreground hover:text-foreground',
                                  )}
                                >
                                  {cand}
                                </button>
                              );
                            })}
                          </div>
                        )}
                    </div>
                  </div>
                );

                return (
                  <form
                    onSubmit={(e) => void handleCreateInvite(e)}
                    className="space-y-4 text-[12px]"
                  >
                    {/* Control Plane Reachability Section */}
                    {tailscaleLoading ? (
                      <div className="flex items-center gap-2 border border-border bg-muted/20 px-3 py-2 text-[11.5px] text-muted-foreground">
                        <Loader2 className="h-3.5 w-3.5 animate-spin shrink-0" />
                        <span>Checking control-plane reachability…</span>
                      </div>
                    ) : needsAddressAttention ? (
                      <div className="space-y-3">
                        <div
                          className="border border-amber-500/40 bg-amber-500/10 p-3 space-y-1.5 text-[11.5px]"
                          role="alert"
                        >
                          <div className="flex items-start gap-2 text-amber-600 dark:text-amber-400 font-medium">
                            <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                            <span>
                              {reachability?.warning ||
                                "Remote machines can't reach localhost. Enable Tailscale Serve or pick a reachable address below."}
                            </span>
                          </div>
                          <p className="text-muted-foreground pl-5">
                            Enable Tailscale Serve below for 1-click private
                            HTTPS, or run{' '}
                            <code className="font-mono text-foreground">
                              {reachability?.remediation ||
                                'sudo computed expose --restart'}
                            </code>{' '}
                            on this host.
                          </p>
                        </div>
                        {addressEditor}
                      </div>
                    ) : (
                      <div className="space-y-2.5">
                        <div className="flex flex-wrap items-center justify-between gap-2 border border-emerald-500/40 bg-emerald-500/10 px-3 py-2 text-[11.5px]">
                          <div className="flex items-center gap-2 min-w-0">
                            <CheckCircle2 className="h-3.5 w-3.5 text-emerald-600 dark:text-emerald-400 shrink-0" />
                            <span className="text-muted-foreground shrink-0">
                              Reachable at
                            </span>
                            <code className="font-mono font-medium text-foreground truncate">
                              {effectiveURL}
                            </code>
                            {tailscaleStatus?.serve_active && (
                              <span className="border border-emerald-500/40 bg-background px-1.5 py-0.5 font-mono text-[9.5px] uppercase text-emerald-600 dark:text-emerald-400 shrink-0">
                                Tailscale Serve
                              </span>
                            )}
                          </div>
                          <button
                            type="button"
                            aria-expanded={inviteAddressExpanded}
                            aria-controls="add-worker-address-panel"
                            onClick={() =>
                              setInviteAddressExpanded((v) => !v)
                            }
                            className="inline-flex items-center gap-1 text-[11px] font-medium text-foreground hover:text-primary shrink-0"
                          >
                            <span>Change address / Tailscale</span>
                            {inviteAddressExpanded ? (
                              <ChevronDown className="h-3.5 w-3.5" />
                            ) : (
                              <ChevronRight className="h-3.5 w-3.5" />
                            )}
                          </button>
                        </div>

                        {inviteAddressExpanded && (
                          <div
                            id="add-worker-address-panel"
                            className="border border-border bg-muted/10 p-3"
                          >
                            {addressEditor}
                          </div>
                        )}
                      </div>
                    )}

                    {/* Essential Fields */}
                    <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                      <div>
                        <label className="block text-[11px] text-muted-foreground mb-1">
                          Worker Name (optional)
                        </label>
                        <input
                          type="text"
                          aria-label="Worker name"
                          value={inviteName}
                          onChange={(e) => setInviteName(e.target.value)}
                          placeholder="Auto-detected from hostname"
                          className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                        />
                      </div>
                      <div>
                        <label className="block text-[11px] text-muted-foreground mb-1">
                          Pool
                        </label>
                        <select
                          aria-label="Worker pool"
                          value={invitePool}
                          onChange={(e) => setInvitePool(e.target.value)}
                          className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                        >
                          <option value="default">default</option>
                          {pools
                            .filter((p) => p.name !== 'default')
                            .map((p) => (
                              <option key={p.id || p.name} value={p.name}>
                                {p.name}
                              </option>
                            ))}
                        </select>
                      </div>
                    </div>

                    {/* Advanced Options Collapsible Disclosure */}
                    <div className="border border-border bg-muted/10">
                      <button
                        type="button"
                        aria-expanded={inviteAdvancedOpen}
                        aria-controls="add-worker-advanced-options"
                        onClick={() => setInviteAdvancedOpen((v) => !v)}
                        className="flex w-full items-center justify-between gap-2 px-3 py-2 text-left hover:bg-muted/25 transition-colors"
                      >
                        <span className="inline-flex items-center gap-1.5 text-[11.5px] font-medium text-foreground">
                          {inviteAdvancedOpen ? (
                            <ChevronDown className="h-3.5 w-3.5 text-muted-foreground" />
                          ) : (
                            <ChevronRight className="h-3.5 w-3.5 text-muted-foreground" />
                          )}
                          <span>Advanced options</span>
                        </span>
                        <span className="font-mono text-[10.5px] text-muted-foreground truncate">
                          {advancedSummary}
                        </span>
                      </button>

                      {inviteAdvancedOpen && (
                        <div
                          id="add-worker-advanced-options"
                          className="border-t border-border p-3 space-y-3.5 bg-background/60"
                        >
                          <div>
                            <label className="block text-[11px] text-muted-foreground mb-1.5">
                              Runtimes
                            </label>
                            <div className="flex flex-wrap items-center gap-2">
                              {INVITE_RUNTIME_OPTIONS.map((rt) => {
                                const active = inviteRuntimes.includes(rt);
                                return (
                                  <button
                                    key={rt}
                                    type="button"
                                    onClick={() => toggleInviteRuntime(rt)}
                                    className={cn(
                                      'inline-flex items-center gap-1.5 border px-2.5 py-1 font-mono text-[11.5px] transition-colors',
                                      active
                                        ? 'border-primary bg-primary/10 text-foreground font-medium'
                                        : 'border-border bg-background text-muted-foreground hover:text-foreground',
                                    )}
                                  >
                                    {active && (
                                      <Check className="h-3 w-3 text-primary" />
                                    )}
                                    <span>{rt}</span>
                                  </button>
                                );
                              })}
                            </div>
                            {!inviteRuntimes.includes('auto') && (
                              <label className="mt-2 flex items-center gap-2 text-[11.5px] text-foreground">
                                <input
                                  type="checkbox"
                                  checked={inviteAutoProvision}
                                  onChange={(e) =>
                                    setInviteAutoProvision(e.target.checked)
                                  }
                                />
                                <span>
                                  Auto-provision missing selected runtimes when
                                  the worker enrolls
                                </span>
                              </label>
                            )}
                          </div>

                          <div>
                            <label className="block text-[11px] text-muted-foreground mb-1">
                              Labels (optional,{' '}
                              <code className="font-mono">k=v</code>{' '}
                              comma-separated)
                            </label>
                            <input
                              type="text"
                              aria-label="Worker labels"
                              value={inviteLabels}
                              onChange={(e) => setInviteLabels(e.target.value)}
                              placeholder="region=us-east, tier=gpu"
                              className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                            />
                          </div>

                          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                            <div className="space-y-1.5">
                              <label className="block text-[11px] text-muted-foreground">
                                Token Usage
                              </label>
                              <div className="inline-flex w-full border border-border bg-background h-8 text-[12px]">
                                <button
                                  type="button"
                                  onClick={() => setInviteReusable(false)}
                                  className={cn(
                                    'flex-1 px-2.5 transition-colors',
                                    !inviteReusable
                                      ? 'compute-selected font-medium'
                                      : 'text-muted-foreground hover:text-foreground',
                                  )}
                                >
                                  Single-use
                                </button>
                                <button
                                  type="button"
                                  onClick={() => setInviteReusable(true)}
                                  className={cn(
                                    'flex-1 border-l border-border px-2.5 transition-colors',
                                    inviteReusable
                                      ? 'compute-selected font-medium'
                                      : 'text-muted-foreground hover:text-foreground',
                                  )}
                                >
                                  Reusable
                                </button>
                              </div>
                              {inviteReusable && (
                                <div className="flex items-center gap-2 pt-1">
                                  <label className="text-[11px] text-muted-foreground">
                                    Max Uses (0 = unlimited):
                                  </label>
                                  <input
                                    type="number"
                                    aria-label="Invite max uses"
                                    min={0}
                                    value={inviteMaxUses}
                                    onChange={(e) =>
                                      setInviteMaxUses(e.target.value)
                                    }
                                    className="h-7 w-20 border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none"
                                  />
                                </div>
                              )}
                            </div>

                            <div>
                              <label className="block text-[11px] text-muted-foreground mb-1">
                                Expiry
                              </label>
                              <div className="inline-flex w-full border border-border bg-background h-8 text-[12px] font-mono">
                                {INVITE_EXPIRY_OPTIONS.map((opt, idx) => (
                                  <button
                                    key={opt.label}
                                    type="button"
                                    onClick={() => setInviteExpiry(opt.seconds)}
                                    className={cn(
                                      'flex-1 transition-colors',
                                      idx > 0 && 'border-l border-border',
                                      inviteExpiry === opt.seconds
                                        ? 'compute-selected font-medium'
                                        : 'text-muted-foreground hover:text-foreground',
                                    )}
                                  >
                                    {opt.label}
                                  </button>
                                ))}
                              </div>
                            </div>
                          </div>
                        </div>
                      )}
                    </div>

                    <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border pt-3">
                      <button
                        type="button"
                        onClick={() => {
                          setInviteOpen(false);
                          setEnrollOpen(true);
                        }}
                        className="inline-flex items-center gap-1.5 text-[11.5px] text-muted-foreground hover:text-foreground transition-colors"
                      >
                        <KeyRound className="h-3 w-3" />
                        <span className="underline underline-offset-2">
                          Need a legacy static token?
                        </span>
                      </button>

                      <div className="flex items-center gap-2">
                        <button
                          type="button"
                          onClick={() => setInviteOpen(false)}
                          className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
                        >
                          Cancel
                        </button>
                        <button
                          type="submit"
                          disabled={creatingInvite}
                          className="flex h-8 items-center gap-1.5 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground disabled:opacity-50"
                        >
                          {creatingInvite && (
                            <Loader2 className="h-3.5 w-3.5 animate-spin" />
                          )}
                          <span>
                            {creatingInvite
                              ? 'Creating…'
                              : 'Create Join Command'}
                          </span>
                        </button>
                      </div>
                    </div>
                  </form>
                );
              })()
            ) : (
              (() => {
                const origin =
                  createdInvite?.control_plane_url || window.location.origin;
                const rawToken = createdInvite?.token || '';
                const pool = createdInvite?.pool_id || invitePool || 'default';
                const name = createdInvite?.name || inviteName.trim();
                const effectiveRuntimes =
                  createdInvite?.runtimes && createdInvite.runtimes.length > 0
                    ? createdInvite.runtimes
                    : inviteRuntimes;
                const { installCmd, composeCmd, binaryCmd } =
                  buildWorkerJoinCommands({
                    origin,
                    token: rawToken,
                    pool,
                    name,
                    runtimes: effectiveRuntimes,
                    serverInstallCommand: createdInvite?.install_command,
                    serverComposeCommand: createdInvite?.docker_compose_command,
                  });
                const activeCmd =
                  inviteCmdTab === 'curl'
                    ? installCmd
                    : inviteCmdTab === 'compose'
                      ? composeCmd
                      : binaryCmd;

                const joinedVcpus = joinedConfirmation?.node?.total_vcpus ?? 0;
                const joinedMemMb = joinedConfirmation?.node?.total_mem_mb ?? 0;
                const joinedDiskMb =
                  joinedConfirmation?.node?.total_disk_mb ?? 0;
                const hasJoinedHardware =
                  joinedVcpus > 0 || joinedMemMb > 0 || joinedDiskMb > 0;

                return (
                  <div className="space-y-4 text-[12px]">
                    {createdInvite?.reachability_warning && (
                      <div
                        className="border border-amber-500/40 bg-amber-500/10 p-3 flex items-start gap-2 text-[11.5px] text-amber-600 dark:text-amber-400"
                        role="alert"
                      >
                        <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                        <span>{createdInvite.reachability_warning}</span>
                      </div>
                    )}

                    {/* Live Join Status Banner */}
                    {joinedConfirmation ? (
                      <div
                        className="border border-success/40 bg-success/10 p-3.5 space-y-2"
                        aria-live="polite"
                      >
                        <div className="flex items-center justify-between gap-2">
                          <div className="flex items-center gap-2 text-success font-medium">
                            <CheckCircle2 className="h-4 w-4 shrink-0" />
                            <span>Worker Connected!</span>
                          </div>
                          <button
                            type="button"
                            onClick={() => setInviteOpen(false)}
                            className="h-7 bg-primary hover:bg-primary-hover px-3 text-[11.5px] font-medium text-primary-foreground"
                          >
                            Done
                          </button>
                        </div>
                        <div className="flex flex-wrap items-center justify-between gap-2 text-[11.5px] font-mono">
                          <div>
                            <span className="font-sans font-medium text-foreground">
                              {joinedConfirmation.node?.name ||
                                joinedConfirmation.node?.id ||
                                'New worker'}
                            </span>
                            {joinedConfirmation.node?.pool_id && (
                              <span className="ml-2 text-muted-foreground">
                                pool:{joinedConfirmation.node.pool_id}
                              </span>
                            )}
                          </div>
                          <RuntimeCapabilityPills
                            runtimes={normalizeRuntimeMap(
                              joinedConfirmation.runtimes,
                            )}
                            compact
                          />
                        </div>
                        <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
                          <div className="font-mono text-[11px] text-muted-foreground">
                            {hasJoinedHardware ? (
                              <>
                                {joinedVcpus} vCPU · {formatMemory(joinedMemMb)}{' '}
                                RAM · {Math.round(joinedDiskMb / 1024)} GB disk
                              </>
                            ) : (
                              'Detecting hardware...'
                            )}
                          </div>
                          {joinedConfirmation.node?.id && (
                            <div className="flex items-center gap-1.5">
                              <button
                                type="button"
                                onClick={() => {
                                  const matched = workers.find(
                                    (w) => w.id === joinedConfirmation.node?.id,
                                  );
                                  const target: WorkerNodeRecord = matched ?? {
                                    id: joinedConfirmation.node?.id || '',
                                    name:
                                      joinedConfirmation.node?.name ||
                                      joinedConfirmation.node?.id ||
                                      'worker',
                                    pool_id:
                                      joinedConfirmation.node?.pool_id || 'default',
                                    role: 'worker',
                                    status: 'ready',
                                    underlay_ip: '',
                                    arch: 'amd64',
                                    total_vcpus: joinedVcpus,
                                    total_mem_mb: joinedMemMb,
                                    total_disk_mb: joinedDiskMb,
                                    agent_version: '',
                                    fc_version: '',
                                    labels_json: '{}',
                                    capabilities_json: '{}',
                                    created_at: '',
                                    updated_at: '',
                                  };
                                  setInviteOpen(false);
                                  setProvisionNodeTarget(target);
                                }}
                                className="inline-flex items-center gap-1 bg-primary px-2.5 py-1 text-[11px] font-medium text-primary-foreground hover:bg-primary-hover"
                              >
                                <Wrench className="h-3 w-3" />
                                <span>Install Dependencies</span>
                              </button>
                              <button
                                type="button"
                                onClick={() => {
                                  const matched = workers.find(
                                    (w) => w.id === joinedConfirmation.node?.id,
                                  );
                                  const target: WorkerNodeRecord = matched ?? {
                                    id: joinedConfirmation.node?.id || '',
                                    name:
                                      joinedConfirmation.node?.name ||
                                      joinedConfirmation.node?.id ||
                                      'worker',
                                    pool_id:
                                      joinedConfirmation.node?.pool_id || 'default',
                                    role: 'worker',
                                    status: 'ready',
                                    underlay_ip: '',
                                    arch: 'amd64',
                                    total_vcpus: joinedVcpus,
                                    total_mem_mb: joinedMemMb,
                                    total_disk_mb: joinedDiskMb,
                                    agent_version: '',
                                    fc_version: '',
                                    labels_json: '{}',
                                    capabilities_json: '{}',
                                    created_at: '',
                                    updated_at: '',
                                  };
                                  setInviteOpen(false);
                                  setShellNodeTarget(target);
                                }}
                                className="inline-flex items-center gap-1 border border-border bg-background px-2.5 py-1 text-[11px] text-foreground hover:border-primary"
                              >
                                <Terminal className="h-3 w-3" />
                                <span>Host Shell</span>
                              </button>
                            </div>
                          )}
                        </div>
                      </div>
                    ) : (
                      <div
                        className="flex items-center gap-2.5 border border-border bg-muted/25 px-3.5 py-2.5 text-[12px]"
                        aria-live="polite"
                      >
                        <Loader2 className="h-4 w-4 shrink-0 animate-spin text-primary" />
                        <div>
                          <div className="font-medium text-foreground">
                            Waiting for worker to connect...
                          </div>
                          <div className="text-[11px] text-muted-foreground">
                            This banner switches automatically as soon as the
                            worker registers over WebSocket.
                          </div>
                        </div>
                      </div>
                    )}

                    {/* Install Method Tabs: Primary One-line Linux Install + Secondary Tabs */}
                    <div className="space-y-2.5">
                      <div
                        role="tablist"
                        aria-label="Worker install method"
                        className="inline-flex flex-wrap border border-border bg-background text-[11.5px]"
                      >
                        <button
                          type="button"
                          role="tab"
                          aria-selected={inviteCmdTab === 'curl'}
                          onClick={() => {
                            setInviteCmdTab('curl');
                            setCopiedInviteCmd(false);
                          }}
                          className={cn(
                            'inline-flex items-center gap-1.5 px-3 py-1.5 transition-colors',
                            inviteCmdTab === 'curl'
                              ? 'bg-primary text-primary-foreground font-medium'
                              : 'text-muted-foreground hover:text-foreground',
                          )}
                        >
                          <span>One-line Linux Install</span>
                          <span
                            className={cn(
                              'px-1 py-0 text-[9.5px] uppercase font-mono',
                              inviteCmdTab === 'curl'
                                ? 'bg-primary-foreground/20 text-primary-foreground'
                                : 'border border-primary/40 text-primary',
                            )}
                          >
                            Recommended
                          </span>
                        </button>
                        <button
                          type="button"
                          role="tab"
                          aria-selected={inviteCmdTab === 'compose'}
                          onClick={() => {
                            setInviteCmdTab('compose');
                            setCopiedInviteCmd(false);
                          }}
                          className={cn(
                            'border-l border-border px-3 py-1.5 transition-colors',
                            inviteCmdTab === 'compose'
                              ? 'bg-primary text-primary-foreground font-medium'
                              : 'text-muted-foreground hover:text-foreground',
                          )}
                        >
                          Docker Compose
                        </button>
                        <button
                          type="button"
                          role="tab"
                          aria-selected={inviteCmdTab === 'binary'}
                          onClick={() => {
                            setInviteCmdTab('binary');
                            setCopiedInviteCmd(false);
                          }}
                          className={cn(
                            'border-l border-border px-3 py-1.5 transition-colors',
                            inviteCmdTab === 'binary'
                              ? 'bg-primary text-primary-foreground font-medium'
                              : 'text-muted-foreground hover:text-foreground',
                          )}
                        >
                          Manual Binary
                        </button>
                      </div>

                      {inviteCmdTab === 'curl' ? (
                        <div
                          role="tabpanel"
                          aria-label="One-line Linux Install"
                          className="border border-primary/50 bg-primary/[0.03] p-3.5 space-y-2.5"
                        >
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <p className="text-[11.5px] text-foreground">
                              Downloads{' '}
                              <code className="font-mono">compute-worker</code>,
                              installs the systemd service, and connects
                              automatically (everything stays in{' '}
                              <code className="font-mono">/opt/compute-worker</code>{' '}
                              for simple rollback).
                            </p>
                            <button
                              type="button"
                              onClick={() => {
                                void navigator.clipboard.writeText(activeCmd);
                                setCopiedInviteCmd(true);
                                setTimeout(
                                  () => setCopiedInviteCmd(false),
                                  1500,
                                );
                              }}
                              className="inline-flex h-8 items-center gap-1.5 bg-primary hover:bg-primary-hover px-3.5 text-[12px] font-medium text-primary-foreground transition-colors shrink-0"
                            >
                              {copiedInviteCmd ? (
                                <Check className="h-3.5 w-3.5" />
                              ) : (
                                <Copy className="h-3.5 w-3.5" />
                              )}
                              <span>
                                {copiedInviteCmd ? 'Copied!' : 'Copy Command'}
                              </span>
                            </button>
                          </div>

                          <pre className="overflow-x-auto bg-[#0a0a0b] p-3 font-mono text-[11.5px] text-[#f5f5f4] whitespace-pre-wrap break-all">
                            {installCmd}
                          </pre>
                        </div>
                      ) : (
                        <div
                          role="tabpanel"
                          aria-label={
                            inviteCmdTab === 'compose'
                              ? 'Docker Compose'
                              : 'Manual Binary'
                          }
                          className="border border-border bg-muted/10 p-3.5 space-y-2.5"
                        >
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <span className="text-[11.5px] text-muted-foreground">
                              {inviteCmdTab === 'compose'
                                ? 'Run a containerized worker using docker-compose.worker.yml.'
                                : 'Use a pre-installed compute-worker binary to enroll and start immediately.'}
                            </span>
                            <button
                              type="button"
                              onClick={() => {
                                void navigator.clipboard.writeText(activeCmd);
                                setCopiedInviteCmd(true);
                                setTimeout(
                                  () => setCopiedInviteCmd(false),
                                  1500,
                                );
                              }}
                              className="inline-flex h-7 items-center gap-1 border border-border bg-background px-2.5 text-[11.5px] text-foreground hover:border-primary"
                            >
                              {copiedInviteCmd ? (
                                <Check className="h-3.5 w-3.5 text-success" />
                              ) : (
                                <Copy className="h-3.5 w-3.5" />
                              )}
                              <span>{copiedInviteCmd ? 'Copied' : 'Copy'}</span>
                            </button>
                          </div>

                          <pre className="overflow-x-auto bg-[#0a0a0b] p-3 font-mono text-[11.5px] text-[#f5f5f4] whitespace-pre-wrap break-all">
                            {activeCmd}
                          </pre>

                          {inviteCmdTab === 'compose' && (
                            <p className="text-[11px] text-muted-foreground">
                              For non-KVM container hosts, pass{' '}
                              <code className="font-mono text-foreground">
                                COMPUTE_RUNTIMES=podman
                              </code>{' '}
                              to run Podman sandboxes without{' '}
                              <code className="font-mono text-foreground">
                                /dev/kvm
                              </code>
                              .
                            </p>
                          )}
                          {inviteCmdTab === 'binary' && (
                            <p className="text-[11px] text-muted-foreground">
                              Passes{' '}
                              <code className="font-mono text-foreground">
                                --run
                              </code>{' '}
                              to enroll and start the worker immediately. Omit{' '}
                              <code className="font-mono text-foreground">
                                --run
                              </code>{' '}
                              to only write credentials and start later via{' '}
                              <code className="font-mono text-foreground">
                                compute-worker run
                              </code>
                              .
                            </p>
                          )}
                        </div>
                      )}
                    </div>

                    {/* Security notice */}
                    <div className="flex items-start gap-2 border border-border bg-muted/15 px-3 py-2 text-[11px] text-muted-foreground">
                      <ShieldCheck className="mt-0.5 h-3.5 w-3.5 shrink-0 text-primary" />
                      <span>
                        Token prefix{' '}
                        <code className="font-mono text-foreground">
                          {createdInvite?.token_prefix || 'cmpj_...'}
                        </code>{' '}
                        is shown once and stored hashed server-side. It is
                        passed via{' '}
                        <code className="font-mono text-foreground">
                          COMPUTE_JOIN_TOKEN
                        </code>{' '}
                        (never in URLs).
                      </span>
                    </div>

                    {/* Active Invites snapshot inside wizard */}
                    {invites.length > 0 && (
                      <div className="space-y-1.5 pt-1">
                        <div className="text-[11px] font-medium text-muted-foreground">
                          Active Invites ({invites.length})
                        </div>
                        <div className="max-h-36 overflow-y-auto divide-y divide-border border border-border bg-background font-mono text-[11px]">
                          {invites.map((inv) => {
                            const st = inviteStatus(inv);
                            const usesLabel = inv.reusable
                              ? `${inv.use_count}/${inv.max_uses > 0 ? inv.max_uses : '∞'}`
                              : `${inv.use_count}/1`;
                            return (
                              <div
                                key={inv.id}
                                className="flex items-center justify-between gap-2 px-3 py-1.5"
                              >
                                <div className="flex flex-wrap items-center gap-2 min-w-0">
                                  <span className="text-foreground">
                                    {inv.token_prefix}
                                  </span>
                                  <span className="text-muted-foreground">
                                    pool:{inv.pool_id}
                                  </span>
                                  <span className="text-muted-foreground tabular">
                                    {usesLabel}
                                  </span>
                                  <span className="text-muted-foreground">
                                    {formatUnixExpiry(inv.expires_at)}
                                  </span>
                                  <span className="border border-border px-1 text-[9.5px] uppercase text-muted-foreground">
                                    {st.label}
                                  </span>
                                </div>
                                <button
                                  type="button"
                                  disabled={Boolean(inv.revoked_at)}
                                  onClick={() => handleRevokeInvite(inv)}
                                  className="shrink-0 text-muted-foreground hover:text-destructive disabled:opacity-40"
                                >
                                  Revoke
                                </button>
                              </div>
                            );
                          })}
                        </div>
                      </div>
                    )}

                    <div className="flex items-center justify-between border-t border-border pt-3">
                      <button
                        type="button"
                        onClick={() => {
                          setInviteStep(1);
                          setCreatedInvite(null);
                          setJoinedConfirmation(null);
                        }}
                        className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
                      >
                        Create Another
                      </button>
                      <button
                        type="button"
                        onClick={() => setInviteOpen(false)}
                        className="h-8 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground"
                      >
                        Done
                      </button>
                    </div>
                  </div>
                );
              })()
            )}
          </div>
        </div>
      )}

      {/* Revoke / Rollback Worker Confirmation Modal */}
      {revokeNodeTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4"
          role="dialog"
          aria-modal="true"
          aria-label="Revoke Worker"
        >
          <form
            onSubmit={handleConfirmRevokeWorker}
            className="w-full max-w-md border border-border bg-background p-5 space-y-4"
          >
            <div className="flex items-center justify-between border-b border-border pb-3">
              <div>
                <h3 className="text-[14px] font-medium text-foreground">
                  Revoke &amp; Roll Back &ldquo;{revokeNodeTarget.name}&rdquo;?
                </h3>
                <p className="font-mono text-[11px] text-muted-foreground">
                  {revokeNodeTarget.id} · pool:{revokeNodeTarget.pool_id}
                </p>
              </div>
              <button
                type="button"
                aria-label="Close revoke worker dialog"
                onClick={() => setRevokeNodeTarget(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <p className="text-[12px] text-muted-foreground leading-relaxed">
              This invalidates the worker&apos;s bearer credential immediately
              and disconnects it from the control plane. Optionally uninstall
              the unified <code className="font-mono text-foreground">/opt/compute-worker</code>{' '}
              home on the host and remove the master record.
            </p>

            <div className="space-y-2 border border-border bg-muted/15 p-3 text-[12px]">
              <label className="flex items-center gap-2 text-foreground">
                <input
                  type="checkbox"
                  checked={rollbackUninstallHost}
                  disabled={revokeNodeTarget.status === 'offline'}
                  onChange={(e) => setRollbackUninstallHost(e.target.checked)}
                  className="accent-primary"
                />
                <span>
                  Uninstall worker home &amp; systemd service on remote host
                  {revokeNodeTarget.status === 'offline' ? ' (offline)' : ''}
                </span>
              </label>
              {rollbackUninstallHost && (
                <label className="flex items-center gap-2 pl-5 text-[11.5px] text-muted-foreground">
                  <input
                    type="checkbox"
                    checked={rollbackKeepData}
                    onChange={(e) => setRollbackKeepData(e.target.checked)}
                    className="accent-primary"
                  />
                  <span>Preserve <code className="font-mono">data/</code> directory on host</span>
                </label>
              )}
              <label className="flex items-center gap-2 text-foreground">
                <input
                  type="checkbox"
                  checked={rollbackRemoveRecord}
                  onChange={(e) => setRollbackRemoveRecord(e.target.checked)}
                  className="accent-primary"
                />
                <span>Remove worker record from control plane</span>
              </label>
            </div>

            <div className="space-y-1">
              <div className="text-[10.5px] text-muted-foreground">
                Manual local rollback command (if host is offline):
              </div>
              <pre className="overflow-x-auto bg-[#0a0a0b] px-2.5 py-1.5 font-mono text-[10.5px] text-[#f5f5f4]">
                sudo /opt/compute-worker/bin/compute-worker uninstall --yes
              </pre>
            </div>

            <div className="flex justify-end gap-2 border-t border-border pt-3">
              <button
                type="button"
                onClick={() => setRevokeNodeTarget(null)}
                className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
              >
                Cancel
              </button>
              <button
                type="submit"
                disabled={rollingBack}
                className="inline-flex h-8 items-center gap-1.5 bg-destructive px-3 text-[12px] font-medium text-destructive-foreground hover:opacity-90 disabled:opacity-50"
              >
                {rollingBack && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                <span>
                  {rollbackUninstallHost || rollbackRemoveRecord
                    ? 'Revoke Credentials'
                    : 'Revoke Credentials'}
                </span>
              </button>
            </div>
          </form>
        </div>
      )}

      {/* Edit Node Allocation & Pool Modal */}
      {editNodeTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4"
          role="dialog"
          aria-modal="true"
          aria-label="Edit Worker Node"
        >
          <form
            onSubmit={handleSaveNodeEdit}
            className="w-full max-w-md border border-border bg-background p-5 space-y-4"
          >
            <div className="flex items-center justify-between border-b border-border pb-3">
              <div>
                <h3 className="text-[14px] font-medium text-foreground">
                  Edit Node Allocation &amp; Pool
                </h3>
                <p className="font-mono text-[11px] text-muted-foreground">
                  {editNodeTarget.name} ({editNodeTarget.id})
                </p>
              </div>
              <button
                type="button"
                aria-label="Close edit node dialog"
                onClick={() => setEditNodeTarget(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="space-y-3 text-[12px]">
              <div className="grid grid-cols-2 gap-3">
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Pool
                  </label>
                  <select
                    aria-label="Node Pool"
                    value={editPoolId}
                    onChange={(e) => setEditPoolId(e.target.value)}
                    className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  >
                    <option value="default">default</option>
                    {pools
                      .filter((p) => p.name !== 'default')
                      .map((p) => (
                        <option key={p.id || p.name} value={p.name}>
                          {p.name}
                        </option>
                      ))}
                  </select>
                </div>

                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Status
                  </label>
                  <select
                    aria-label="Node Status"
                    value={editStatus}
                    onChange={(e) => setEditStatus(e.target.value)}
                    className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  >
                    <option value="ready">ready</option>
                    <option value="cordoned">cordoned</option>
                    <option value="draining">draining</option>
                    <option value="offline">offline</option>
                  </select>
                </div>
              </div>

              <div className="grid grid-cols-3 gap-2">
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Alloc vCPUs (max{' '}
                    {editNodeTarget.physical_vcpus || editNodeTarget.total_vcpus}
                    )
                  </label>
                  <input
                    type="number"
                    min={0}
                    max={
                      editNodeTarget.physical_vcpus ||
                      editNodeTarget.total_vcpus ||
                      undefined
                    }
                    value={editAllocVcpus}
                    onChange={(e) => setEditAllocVcpus(e.target.value)}
                    className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Alloc RAM MB (max{' '}
                    {editNodeTarget.physical_mem_mb || editNodeTarget.total_mem_mb}
                    )
                  </label>
                  <input
                    type="number"
                    min={0}
                    max={
                      editNodeTarget.physical_mem_mb ||
                      editNodeTarget.total_mem_mb ||
                      undefined
                    }
                    value={editAllocMemMb}
                    onChange={(e) => setEditAllocMemMb(e.target.value)}
                    className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none"
                  />
                </div>
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Alloc Disk GB (max{' '}
                    {Math.round(
                      (editNodeTarget.physical_disk_mb ||
                        editNodeTarget.total_disk_mb ||
                        0) / 1024,
                    )}
                    )
                  </label>
                  <input
                    type="number"
                    min={0}
                    max={
                      Math.round(
                        (editNodeTarget.physical_disk_mb ||
                          editNodeTarget.total_disk_mb ||
                          0) / 1024,
                      ) || undefined
                    }
                    value={editAllocDiskGb}
                    onChange={(e) => setEditAllocDiskGb(e.target.value)}
                    className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground tabular focus:border-primary focus:outline-none"
                  />
                </div>
              </div>
            </div>

            <div className="flex justify-end gap-2 border-t border-border pt-3">
              <button
                type="button"
                onClick={() => setEditNodeTarget(null)}
                className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
              >
                Cancel
              </button>
              <button
                type="submit"
                className="h-8 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground"
              >
                Save Allocation
              </button>
            </div>
          </form>
        </div>
      )}

      {/* Migrate Pool Modal */}
      {migratePoolTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4"
          role="dialog"
          aria-modal="true"
          aria-label="Migrate Pool"
        >
          <form
            onSubmit={handleMigratePoolSubmit}
            className="w-full max-w-md border border-border bg-background p-5 space-y-4"
          >
            <div className="flex items-center justify-between border-b border-border pb-3">
              <div>
                <h3 className="text-[14px] font-medium text-foreground">
                  Migrate Pool &ldquo;{migratePoolTarget.name}&rdquo;
                </h3>
                <p className="text-[11px] text-muted-foreground">
                  Move workers and/or sandboxes to a destination pool or worker
                  node.
                </p>
              </div>
              <button
                type="button"
                aria-label="Close migrate pool dialog"
                onClick={() => setMigratePoolTarget(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="space-y-3 text-[12px]">
              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  Destination Pool
                </label>
                <select
                  aria-label="Destination Pool"
                  value={migrateDestPool}
                  onChange={(e) => setMigrateDestPool(e.target.value)}
                  className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="">(keep / select target worker)</option>
                  {pools
                    .filter((p) => p.name !== migratePoolTarget.name)
                    .map((p) => (
                      <option key={p.id || p.name} value={p.name}>
                        {p.name}
                      </option>
                    ))}
                </select>
              </div>

              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  Target Worker Node (optional)
                </label>
                <select
                  aria-label="Target Worker Node"
                  value={migrateDestWorker}
                  onChange={(e) => setMigrateDestWorker(e.target.value)}
                  className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="">Auto-select in destination pool</option>
                  {workers.map((w) => (
                    <option key={w.id} value={w.id}>
                      {w.name} ({w.pool_id} · {w.status})
                    </option>
                  ))}
                </select>
              </div>

              <p className="text-[11px] text-muted-foreground">
                Migrates sandbox disks in this pool onto the destination worker/pool.
              </p>

              <div className="space-y-1.5 pt-1">
                <label className="flex items-center gap-2 text-foreground">
                  <input
                    type="checkbox"
                    checked={migrateWorkersFlag}
                    onChange={(e) => setMigrateWorkersFlag(e.target.checked)}
                    className="accent-primary"
                  />
                  <span>Also move worker nodes into destination pool</span>
                </label>
              </div>
            </div>

            <div className="flex justify-end gap-2 border-t border-border pt-3">
              <button
                type="button"
                onClick={() => setMigratePoolTarget(null)}
                className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
              >
                Cancel
              </button>
              <button
                type="submit"
                className="h-8 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground"
              >
                Start Pool Migration
              </button>
            </div>
          </form>
        </div>
      )}

      {/* Migrate Worker Modal */}
      {migrateWorkerTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4"
          role="dialog"
          aria-modal="true"
          aria-label="Migrate Worker"
        >
          <form
            onSubmit={handleMigrateWorkerSubmit}
            className="w-full max-w-md border border-border bg-background p-5 space-y-4"
          >
            <div className="flex items-center justify-between border-b border-border pb-3">
              <div>
                <h3 className="text-[14px] font-medium text-foreground">
                  Migrate Worker &ldquo;{migrateWorkerTarget.name}&rdquo;
                </h3>
                <p className="text-[11px] text-muted-foreground">
                  Evacuate sandboxes off this worker node to other healthy nodes.
                </p>
              </div>
              <button
                type="button"
                aria-label="Close migrate worker dialog"
                onClick={() => setMigrateWorkerTarget(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="space-y-3 text-[12px]">
              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  Destination Worker Node (optional)
                </label>
                <select
                  aria-label="Destination Worker Node"
                  value={migrateWorkerDestWorker}
                  onChange={(e) => setMigrateWorkerDestWorker(e.target.value)}
                  className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="">Auto-select healthy worker</option>
                  {workers
                    .filter((w) => w.id !== migrateWorkerTarget.id)
                    .map((w) => (
                      <option key={w.id} value={w.id}>
                        {w.name} ({w.pool_id} · {w.status})
                      </option>
                    ))}
                </select>
              </div>

              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  Destination Pool (optional)
                </label>
                <select
                  aria-label="Destination Pool"
                  value={migrateWorkerDestPool}
                  onChange={(e) => setMigrateWorkerDestPool(e.target.value)}
                  className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="">Keep current pool / auto-place</option>
                  {pools.map((p) => (
                    <option key={p.id || p.name} value={p.name}>
                      {p.name}
                    </option>
                  ))}
                </select>
              </div>

              <p className="text-[11px] text-muted-foreground">
                Migrates all sandbox disks off this worker host cleanly.
              </p>

              <label className="flex items-center gap-2 text-foreground pt-1">
                <input
                  type="checkbox"
                  checked={migrateWorkerCordon}
                  onChange={(e) => setMigrateWorkerCordon(e.target.checked)}
                  className="accent-primary"
                />
                <span>Cordon source worker before migrating</span>
              </label>
            </div>

            <div className="flex justify-end gap-2 border-t border-border pt-3">
              <button
                type="button"
                onClick={() => setMigrateWorkerTarget(null)}
                className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
              >
                Cancel
              </button>
              <button
                type="submit"
                className="h-8 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground"
              >
                Start Worker Migration
              </button>
            </div>
          </form>
        </div>
      )}
      {shellNodeTarget && (
        <WorkerShellModal
          node={shellNodeTarget}
          onClose={() => setShellNodeTarget(null)}
        />
      )}
      {provisionNodeTarget && (
        <WorkerProvisionModal
          node={provisionNodeTarget}
          onClose={() => setProvisionNodeTarget(null)}
          onOpenShell={() => {
            const target = provisionNodeTarget;
            setProvisionNodeTarget(null);
            setShellNodeTarget(target);
          }}
          onUpdated={() => {
            void loadData();
            onRefresh?.();
          }}
        />
      )}
    </div>
  );
}
