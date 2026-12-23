import { useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertTriangle,
  Box,
  ChevronDown,
  Cpu,
  Monitor,
  Network,
  Play,
  Plus,
  Shield,
  Terminal,
  X,
} from 'lucide-react';
import { toast } from 'sonner';

import { CopyButton } from '@/components/copy-button';
import { api, errorMessage } from '@/lib/api';
import type {
  ClusterCapabilitiesResponse,
  CreateVMRequest,
  DaemonConfig,
  ImageListItem,
  NetworkIsolationMode,
  NetworkResponse,
  SSHKey,
  StatsResult,
  Template,
  WorkerNodeRecord,
  WorkerPoolRecord,
} from '@/lib/types';
import { cn, dedupeWorkerPools } from '@/lib/utils';

type RuntimeKind = 'firecracker' | 'qemu' | 'podman';
type NetworkMode = 'isolated' | 'shared';

interface CreateVMDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  config?: DaemonConfig | null;
  images?: ImageListItem[];
  workers?: WorkerNodeRecord[];
  pools?: WorkerPoolRecord[];
  templates?: Template[];
  stats?: StatsResult | null;
  capabilities?: ClusterCapabilitiesResponse | null;
  networks?: NetworkResponse[];
  onNetworkCreated?: () => void;
  onCreate: (payload: CreateVMRequest, autoStart: boolean) => Promise<void>;
  onBulkCreate?: (payloads: CreateVMRequest[], autoStart: boolean) => Promise<void>;
}

const RUNTIME_OPTIONS: Array<{
  id: RuntimeKind;
  label: string;
  subtitle: string;
  icon: typeof Cpu;
}> = [
  {
    id: 'firecracker',
    label: 'MicroVM',
    subtitle: 'Firecracker',
    icon: Cpu,
  },
  {
    id: 'qemu',
    label: 'Full VM',
    subtitle: 'QEMU / KVM',
    icon: Monitor,
  },
  {
    id: 'podman',
    label: 'Container',
    subtitle: 'Podman OCI',
    icon: Box,
  },
];

const PODMAN_QUICK_IMAGES = ['ubuntu:24.04', 'alpine:3.20', 'redis:7', 'postgres:16'];

function shellQuote(value: string): string {
  if (/^[a-zA-Z0-9._/:@=-]+$/.test(value)) return value;
  return `'${value.replace(/'/g, "'\\''")}'`;
}

type PlacementMode = 'auto' | 'pool' | 'worker';

interface Preset {
  vcpus: 1 | 2 | 4;
  label: string;
  defaultMemoryMb: number;
}

const PRESETS: Preset[] = [
  { vcpus: 1, label: 'micro', defaultMemoryMb: 512 },
  { vcpus: 2, label: 'small', defaultMemoryMb: 1024 },
  { vcpus: 4, label: 'medium', defaultMemoryMb: 2048 },
];

const DEFAULT_DISK_GB = 20;
const HOST_RESERVE_MB = 256;

function formatMemory(mb: number): string {
  if (mb >= 1024) {
    const gb = mb / 1024;
    return Number.isInteger(gb) ? `${gb} GB` : `${gb.toFixed(1)} GB`;
  }
  return `${mb} MB`;
}

export function CreateVMDialog({
  open,
  onOpenChange,
  config,
  images: propImages,
  workers: propWorkers,
  pools: propPools,
  templates: propTemplates,
  stats: propStats,
  capabilities,
  networks: propNetworks,
  onNetworkCreated,
  onCreate,
  onBulkCreate,
}: CreateVMDialogProps) {
  const defaultImageName = config?.defaults?.image || 'ubuntu-24';
  const [runtime, setRuntime] = useState<RuntimeKind>('firecracker');
  const [vcpus, setVcpus] = useState<1 | 2 | 4>(1);
  const [memoryMbInput, setMemoryMbInput] = useState('512');
  const [diskGbInput, setDiskGbInput] = useState(String(DEFAULT_DISK_GB));
  const [countInput, setCountInput] = useState('1');
  const [sandboxName, setSandboxName] = useState('');
  const [selectedImage, setSelectedImage] = useState(defaultImageName);
  const [fromSource, setFromSource] = useState('fresh');
  // QEMU-specific options
  const [qemuImage, setQemuImage] = useState('ubuntu-24.04-cloudimg');
  const [qemuUefi, setQemuUefi] = useState(false);
  const [qemuIsoPath, setQemuIsoPath] = useState('');
  // Podman-specific options
  const [podmanImage, setPodmanImage] = useState('ubuntu:24.04');
  const [podmanCmd, setPodmanCmd] = useState('');
  // Placement & access
  const [placementMode, setPlacementMode] = useState<PlacementMode>('auto');
  const [selectedPoolId, setSelectedPoolId] = useState('');
  const [selectedWorkerId, setSelectedWorkerId] = useState('');
  const [sshKeyId, setSshKeyId] = useState('');
  const [sshPassword, setSshPassword] = useState('');
  // Network options
  const [networkMode, setNetworkMode] = useState<NetworkMode>('isolated');
  const [selectedNetworkId, setSelectedNetworkId] = useState('');
  const [networkIsolation, setNetworkIsolation] =
    useState<NetworkIsolationMode>('account');
  const [createNetOpen, setCreateNetOpen] = useState(false);
  const [newNetName, setNewNetName] = useState('');
  const [newNetCidr, setNewNetCidr] = useState('');
  const [creatingNet, setCreatingNet] = useState(false);
  const [createNetError, setCreateNetError] = useState<string | null>(null);
  const [protectedVM, setProtectedVM] = useState(false);
  const [buildCommand, setBuildCommand] = useState('');
  const [startupScript, setStartupScript] = useState('');

  const [fetchedTemplates, setFetchedTemplates] = useState<Template[]>([]);
  const [fetchedWorkers, setFetchedWorkers] = useState<WorkerNodeRecord[]>([]);
  const [fetchedPools, setFetchedPools] = useState<WorkerPoolRecord[]>([]);
  const [fetchedNetworks, setFetchedNetworks] = useState<NetworkResponse[]>([]);
  const [createdNetworks, setCreatedNetworks] = useState<NetworkResponse[]>([]);
  const [sshKeys, setSshKeys] = useState<SSHKey[]>([]);
  const [fetchedStats, setFetchedStats] = useState<StatsResult | null>(null);

  const availableImages = useMemo<Array<{ name: string; description?: string }>>(() => {
    if (propImages && propImages.length > 0) {
      return propImages.map((img) => ({
        name: img.name,
        description: img.description || (img.name === 'ubuntu-24' ? 'Ubuntu 24.04 LTS' : img.name),
      }));
    }
    const cfgAvailable = config?.images?.available;
    if (cfgAvailable && cfgAvailable.length > 0) {
      return cfgAvailable.map((item) => {
        const imgName = typeof item === 'string' ? item : item.name;
        const imgDesc = typeof item === 'string' ? undefined : item.description;
        return {
          name: imgName,
          description: imgDesc || (imgName === 'ubuntu-24' ? 'Ubuntu 24.04 LTS' : imgName),
        };
      });
    }
    return [{ name: defaultImageName, description: 'Ubuntu 24.04 LTS' }];
  }, [propImages, config, defaultImageName]);

  const memoryTouchedRef = useRef(false);
  const runtimeTouchedRef = useRef(false);
  const hasPropTemplatesRef = useRef(Boolean(propTemplates && propTemplates.length > 0));
  const hasPropWorkersRef = useRef(Boolean(propWorkers && propWorkers.length > 0));
  const hasPropPoolsRef = useRef(Boolean(propPools && propPools.length > 0));
  const hasPropNetworksRef = useRef(propNetworks !== undefined);
  const hasPropStatsRef = useRef(Boolean(propStats));
  hasPropTemplatesRef.current = Boolean(propTemplates && propTemplates.length > 0);
  hasPropWorkersRef.current = Boolean(propWorkers && propWorkers.length > 0);
  hasPropPoolsRef.current = Boolean(propPools && propPools.length > 0);
  hasPropNetworksRef.current = propNetworks !== undefined;
  hasPropStatsRef.current = Boolean(propStats);

  const templates = useMemo(
    () => (propTemplates && propTemplates.length > 0 ? propTemplates : fetchedTemplates),
    [propTemplates, fetchedTemplates],
  );
  const workers = useMemo(
    () => (propWorkers && propWorkers.length > 0 ? propWorkers : fetchedWorkers),
    [propWorkers, fetchedWorkers],
  );
  const pools = useMemo(
    () => dedupeWorkerPools(propPools && propPools.length > 0 ? propPools : fetchedPools),
    [propPools, fetchedPools],
  );
  const networks = useMemo(() => {
    const base = propNetworks !== undefined ? propNetworks : fetchedNetworks;
    const byId = new Map<string, NetworkResponse>();
    for (const n of base) byId.set(n.id, n);
    for (const n of createdNetworks) {
      if (!byId.has(n.id)) byId.set(n.id, n);
    }
    return Array.from(byId.values());
  }, [propNetworks, fetchedNetworks, createdNetworks]);
  const stats = propStats ?? fetchedStats;

  useEffect(() => {
    if (!open || !capabilities?.runtimes || runtimeTouchedRef.current) return;
    const fcCap = capabilities.runtimes.firecracker;
    if (!fcCap || fcCap.available) return;
    const fallbackOrder: RuntimeKind[] = ['firecracker', 'qemu', 'podman'];
    const defRt = capabilities.default_runtime as RuntimeKind | undefined;
    if (defRt && capabilities.runtimes[defRt]?.available) {
      setRuntime(defRt);
      return;
    }
    const firstAvail = fallbackOrder.find((r) => capabilities.runtimes[r]?.available);
    if (firstAvail) setRuntime(firstAvail);
  }, [open, capabilities]);

  useEffect(() => {
    if (!open || !capabilities?.default_images) return;
    if (capabilities.default_images.qemu) {
      setQemuImage((cur) => (cur === 'ubuntu-24.04-cloudimg' ? capabilities.default_images!.qemu : cur));
    }
    if (capabilities.default_images.podman) {
      setPodmanImage((cur) => (cur === 'ubuntu:24.04' ? capabilities.default_images!.podman : cur));
    }
  }, [open, capabilities]);

  useEffect(() => {
    if (!open) return;
    if (!hasPropTemplatesRef.current) {
      void api
        .listTemplates()
        .then((res) => setFetchedTemplates(res || []))
        .catch(() => setFetchedTemplates([]));
    }
    if (!hasPropWorkersRef.current) {
      void api
        .listWorkers()
        .then((res) => setFetchedWorkers(res || []))
        .catch(() => setFetchedWorkers([]));
    }
    if (!hasPropPoolsRef.current) {
      void api
        .listPools()
        .then((res) => setFetchedPools(res || []))
        .catch(() => setFetchedPools([]));
    }
    if (!hasPropNetworksRef.current) {
      void api
        .listNetworks()
        .then((res) => setFetchedNetworks(res || []))
        .catch(() => setFetchedNetworks([]));
    }
    void api
      .listKeys()
      .then((res) => setSshKeys(res || []))
      .catch(() => setSshKeys([]));
    if (!hasPropStatsRef.current) {
      void api
        .stats()
        .then((res) => setFetchedStats(res))
        .catch(() => setFetchedStats(null));
    }
  }, [open]);

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        if (createNetOpen) {
          setCreateNetOpen(false);
          setCreateNetError(null);
          return;
        }
        onOpenChange(false);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [open, createNetOpen, onOpenChange]);

  const selectedWorker = useMemo(
    () => workers.find((w) => w.id === selectedWorkerId) ?? null,
    [workers, selectedWorkerId],
  );

  // Keep the default memory inside the target node/cluster's actual headroom on initial open
  // without overwriting user edits when live stats refresh or clamping remote workers to control-plane RAM.
  const maxUsableMb = useMemo(() => {
    if (placementMode === 'worker') {
      if (!selectedWorker) return null;
      const allocMem = selectedWorker.allocated_mem_mb || selectedWorker.total_mem_mb || 0;
      const usedMem = selectedWorker.used_mem_mb ?? 0;
      const freeMem = Math.max(0, allocMem - usedMem);
      return freeMem > 0 ? Math.max(128, freeMem) : null;
    }
    if (placementMode === 'pool' && selectedPoolId) {
      const poolWorkers = workers.filter(
        (w) => w.pool_id === selectedPoolId && (!w.status || w.status === 'ready'),
      );
      const maxPoolFree = poolWorkers.reduce((max, w) => {
        const alloc = w.allocated_mem_mb || w.total_mem_mb || 0;
        const free = Math.max(0, alloc - (w.used_mem_mb ?? 0));
        return Math.max(max, free);
      }, 0);
      return maxPoolFree > 0 ? Math.max(128, maxPoolFree) : null;
    }
    const available = stats?.host_memory_available_mb ?? 0;
    const localHeadroom = available > 0 ? Math.max(128, available - HOST_RESERVE_MB) : 0;
    const maxWorkerFree = workers
      .filter((w) => !w.status || w.status === 'ready')
      .reduce((max, w) => {
        const alloc = w.allocated_mem_mb || w.total_mem_mb || 0;
        const free = Math.max(0, alloc - (w.used_mem_mb ?? 0));
        return Math.max(max, free);
      }, 0);
    const best = Math.max(localHeadroom, maxWorkerFree);
    return best > 0 ? best : null;
  }, [placementMode, selectedWorker, selectedPoolId, workers, stats]);

  useEffect(() => {
    if (!open || !maxUsableMb || memoryTouchedRef.current) return;
    setMemoryMbInput((current) => {
      const n = Number(current);
      if (!Number.isFinite(n) || n <= 0) return current;
      return String(Math.min(n, maxUsableMb));
    });
  }, [open, maxUsableMb]);

  // Never keep a typed password or stale inputs in memory after the dialog closes.
  useEffect(() => {
    if (!open) {
      memoryTouchedRef.current = false;
      runtimeTouchedRef.current = false;
      setRuntime('firecracker');
      setSandboxName('');
      setVcpus(1);
      setMemoryMbInput('512');
      setCountInput('1');
      setProtectedVM(false);
      setSshPassword('');
      setSshKeyId('');
      setNetworkMode('isolated');
      setSelectedNetworkId('');
      setNetworkIsolation('account');
      setCreateNetOpen(false);
      setNewNetName('');
      setNewNetCidr('');
      setCreateNetError(null);
      setDiskGbInput(String(DEFAULT_DISK_GB));
      setSelectedImage(defaultImageName);
      setFromSource('fresh');
      setQemuImage(capabilities?.default_images?.qemu || 'ubuntu-24.04-cloudimg');
      setQemuUefi(false);
      setQemuIsoPath('');
      setPodmanImage(capabilities?.default_images?.podman || 'ubuntu:24.04');
      setPodmanCmd('');
      setPlacementMode('auto');
      setSelectedPoolId('');
      setSelectedWorkerId('');
      setCreatedNetworks([]);
    }
  }, [open, defaultImageName, capabilities]);

  if (!open) return null;

  const minMemoryMb = runtime === 'podman' ? 64 : 128;
  const minDiskGb = 1;
  const parsedMemory = Number(memoryMbInput);
  const memoryMb = Math.max(
    minMemoryMb,
    Math.round(Number.isFinite(parsedMemory) && parsedMemory > 0 ? parsedMemory : 512),
  );
  const parsedDisk = diskGbInput.trim() === '' ? DEFAULT_DISK_GB : Number(diskGbInput);
  const diskGb = Math.max(
    minDiskGb,
    Math.round(Number.isFinite(parsedDisk) ? parsedDisk : DEFAULT_DISK_GB),
  );
  const count = Math.max(1, Math.min(20, Math.round(Number(countInput) || 1)));

  const willQueue = maxUsableMb !== null && memoryMb > maxUsableMb;
  const defaultKey = sshKeys.find((k) => k.is_default) ?? null;
  const selectedNetwork =
    networkMode === 'shared'
      ? networks.find((n) => n.id === selectedNetworkId || n.name === selectedNetworkId) ?? null
      : null;

  const cliCommand = (() => {
    const parts: string[] = ['compute', 'vm', 'create'];
    if (runtime === 'qemu') parts.push('--full-vm');
    else if (runtime === 'podman') parts.push('--container');
    if (sandboxName.trim()) {
      parts.push('--name', shellQuote(sandboxName.trim()));
    }
    parts.push('--vcpus', String(vcpus));
    parts.push('--memory', String(memoryMb));
    parts.push('--disk', String(diskGb));
    if (runtime === 'firecracker') {
      if (fromSource.startsWith('tpl:')) {
        parts.push('--template', shellQuote(fromSource.slice(4)));
      } else if (fromSource.startsWith('img:')) {
        parts.push('--image', shellQuote(fromSource.slice(4)));
      } else {
        parts.push('--image', shellQuote(selectedImage || defaultImageName));
      }
    } else if (runtime === 'qemu') {
      if (qemuImage.trim()) parts.push('--image', shellQuote(qemuImage.trim()));
      if (qemuUefi) parts.push('--uefi');
      if (qemuIsoPath.trim()) parts.push('--iso', shellQuote(qemuIsoPath.trim()));
    } else if (runtime === 'podman') {
      if (podmanImage.trim()) parts.push('--image', shellQuote(podmanImage.trim()));
      if (podmanCmd.trim()) parts.push('--cmd', shellQuote(podmanCmd.trim()));
    }
    if (selectedNetwork) {
      parts.push('--network', shellQuote(selectedNetwork.name || selectedNetwork.id));
    } else if (networkIsolation === 'isolated') {
      parts.push('--isolated');
    }
    if (placementMode === 'pool' && selectedPoolId) {
      parts.push('--pool', shellQuote(selectedPoolId));
    } else if (placementMode === 'worker' && selectedWorkerId) {
      parts.push('--worker', shellQuote(selectedWorkerId));
    }
    parts.push('--start');
    return parts.join(' ');
  })();

  async function handleCreateNetwork() {
    if (creatingNet) return;
    const trimmedName = newNetName.trim();
    if (!trimmedName) {
      const msg = 'Network name is required';
      setCreateNetError(msg);
      toast.error(msg);
      return;
    }
    if (!/^[a-z0-9][a-z0-9-]{0,62}$/.test(trimmedName)) {
      const msg = 'Use lowercase letters, numbers, and hyphens (e.g. app-mesh)';
      setCreateNetError(msg);
      toast.error(msg);
      return;
    }
    setCreateNetError(null);
    setCreatingNet(true);
    try {
      const created = await api.createNetwork({
        name: trimmedName,
        cidr: newNetCidr.trim() || undefined,
      });
      setCreatedNetworks((prev) => [...prev, created]);
      setNetworkMode('shared');
      setSelectedNetworkId(created.id);
      setNewNetName('');
      setNewNetCidr('');
      setCreateNetError(null);
      setCreateNetOpen(false);
      toast.success(`Created network ${created.name}`);
      onNetworkCreated?.();
    } catch (err) {
      const msg = errorMessage(err);
      setCreateNetError(msg);
      toast.error(`Failed to create network: ${msg}`);
    } finally {
      setCreatingNet(false);
    }
  }

  function handleCreateNetworkKeyDown(e: React.KeyboardEvent<HTMLInputElement>) {
    if (e.key === 'Enter') {
      e.preventDefault();
      e.stopPropagation();
      void handleCreateNetwork();
    }
  }

  function handleSelectRuntime(next: RuntimeKind) {
    const cap = capabilities?.runtimes?.[next];
    if (cap && !cap.available) return;
    runtimeTouchedRef.current = true;
    setRuntime(next);
    if (diskGbInput === '0' || diskGbInput.trim() === '') {
      setDiskGbInput(String(DEFAULT_DISK_GB));
    }
  }

  function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    const baseName = sandboxName.trim();
    const calculatedDiskMb = Math.max(1, Math.round(diskGb)) * 1024;
    const totalToCreate = Math.max(1, count);

    let runtimeConfig: Record<string, unknown> | undefined;
    if (runtime === 'qemu') {
      const rc: Record<string, unknown> = {};
      if (qemuUefi) rc.uefi = true;
      if (qemuIsoPath.trim()) rc.iso_path = qemuIsoPath.trim();
      if (Object.keys(rc).length > 0) runtimeConfig = rc;
    } else if (runtime === 'podman') {
      if (podmanCmd.trim()) {
        runtimeConfig = { cmd: podmanCmd.trim() };
      }
    }

    const payloads: CreateVMRequest[] = Array.from({ length: totalToCreate }, (_, i) => {
      let name: string | undefined;
      if (baseName) {
        name = totalToCreate > 1 ? `${baseName}-${i + 1}` : baseName;
      }

      const payload: CreateVMRequest = {
        name: name || undefined,
        runtime,
        runtime_config: runtimeConfig,
        vcpus,
        memory_mb: memoryMb,
        disk_mb: calculatedDiskMb,
        public_ip_enabled: true,
        network_isolation: networkIsolation,
        network_id: networkMode === 'shared' && selectedNetworkId ? selectedNetworkId : undefined,
        protected: protectedVM,
        ssh_key_id: sshKeyId && sshKeyId !== 'none' ? sshKeyId : undefined,
        ssh_no_default_key: sshKeyId === 'none' || undefined,
        ssh_password: sshPassword || undefined,
        command: buildCommand.trim() || undefined,
        build_command: buildCommand.trim() || undefined,
        startup_script: startupScript.trim() || undefined,
      };

      if (placementMode === 'pool' && selectedPoolId) {
        payload.pool_id = selectedPoolId;
      } else if (placementMode === 'worker' && selectedWorkerId) {
        payload.worker_id = selectedWorkerId;
        if (selectedWorker?.pool_id) {
          payload.pool_id = selectedWorker.pool_id;
        }
      }

      if (runtime === 'firecracker') {
        if (fromSource.startsWith('tpl:')) {
          payload.template = fromSource.slice(4);
        } else if (fromSource.startsWith('img:')) {
          payload.image = fromSource.slice(4);
        } else {
          payload.image = selectedImage || defaultImageName;
        }
      } else if (runtime === 'qemu') {
        payload.image = qemuImage.trim() || 'ubuntu-24.04-cloudimg';
      } else if (runtime === 'podman') {
        payload.image = podmanImage.trim() || 'ubuntu:24.04';
      }

      return payload;
    });

    onOpenChange(false);
    memoryTouchedRef.current = false;
    runtimeTouchedRef.current = false;
    setRuntime('firecracker');
    setSandboxName('');
    setBuildCommand('');
    setStartupScript('');
    setSshPassword('');
    setNetworkMode('isolated');
    setSelectedNetworkId('');
    setNetworkIsolation('account');
    setCreateNetOpen(false);
    setNewNetName('');
    setNewNetCidr('');
    setCreateNetError(null);
    setProtectedVM(false);
    setDiskGbInput(String(DEFAULT_DISK_GB));
    setMemoryMbInput('512');
    setSelectedImage(defaultImageName);
    setFromSource('fresh');
    setQemuImage(capabilities?.default_images?.qemu || 'ubuntu-24.04-cloudimg');
    setQemuUefi(false);
    setQemuIsoPath('');
    setPodmanImage(capabilities?.default_images?.podman || 'ubuntu:24.04');
    setPodmanCmd('');
    setPlacementMode('auto');
    setSelectedPoolId('');
    setSelectedWorkerId('');
    setCountInput('1');

    if (payloads.length > 1) {
      if (onBulkCreate) {
        void onBulkCreate(payloads, true).catch(() => {});
      } else {
        void api.bulkCreateVMs({
          items: payloads.map((p) => ({ ...p, auto_start: true })),
          async: true,
        }).catch(() => {});
      }
      return;
    }

    void onCreate(payloads[0], true).catch(() => {});
  }

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 overflow-y-auto"
      onClick={() => onOpenChange(false)}
    >
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby="advanced-create-title"
        className="w-full max-w-[540px] max-h-[92vh] overflow-y-auto border border-border bg-background p-6 text-foreground my-auto"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="flex items-center justify-between mb-5">
          <div>
            <h2
              id="advanced-create-title"
              className="text-[15px] font-medium text-foreground"
            >
              New sandbox
            </h2>
            <p className="mt-0.5 font-mono text-[10.5px] text-muted-foreground">
              {runtime === 'firecracker'
                ? 'Ubuntu 24.04 LTS (ubuntu-24)'
                : runtime === 'qemu'
                  ? `QEMU full VM (${qemuImage || 'ubuntu-24.04-cloudimg'})`
                  : `Podman container (${podmanImage || 'ubuntu:24.04'})`}
            </p>
          </div>
          <button
            type="button"
            onClick={() => onOpenChange(false)}
            className="text-muted-foreground hover:text-foreground transition-colors"
            aria-label="Close modal"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <label className="block text-[12px] text-muted-foreground">
              Runtime
            </label>
            <div className="grid grid-cols-3 gap-2">
              {RUNTIME_OPTIONS.map((opt) => {
                const Icon = opt.icon;
                const cap = capabilities?.runtimes?.[opt.id];
                const isUnavailable = Boolean(cap && !cap.available);
                const selected = runtime === opt.id;
                return (
                  <button
                    key={opt.id}
                    type="button"
                    disabled={isUnavailable}
                    onClick={() => handleSelectRuntime(opt.id)}
                    aria-pressed={selected}
                    title={isUnavailable ? cap?.reason_unavailable || 'Unavailable on cluster' : opt.label}
                    className={cn(
                      'flex flex-col items-start border p-2.5 text-left transition-colors',
                      selected
                        ? 'border-primary bg-selected text-selected-foreground'
                        : isUnavailable
                          ? 'border-border/60 bg-muted/20 text-muted-foreground opacity-60 cursor-not-allowed'
                          : 'border-border bg-background text-foreground hover:border-foreground/40 cursor-pointer',
                    )}
                  >
                    <div className="flex w-full items-center justify-between gap-1">
                      <Icon className={cn('h-3.5 w-3.5', selected ? 'text-primary' : 'text-muted-foreground')} />
                      <span
                        className={cn(
                          'border px-1 py-0.5 font-mono text-[8.5px] uppercase leading-none',
                          cap
                            ? cap.available
                              ? 'border-success/40 bg-success/10 text-success'
                              : 'border-destructive/40 bg-destructive/10 text-destructive'
                            : 'border-border bg-muted/30 text-muted-foreground',
                        )}
                      >
                        {cap ? (cap.available ? 'ready' : 'unavail') : 'default'}
                      </span>
                    </div>
                    <span className="mt-1.5 text-[12px] font-medium leading-tight">
                      {opt.label}
                    </span>
                    <span className="text-[10px] text-muted-foreground leading-tight">
                      {opt.subtitle}
                    </span>
                    {isUnavailable && cap?.reason_unavailable ? (
                      <span className="mt-1 line-clamp-2 font-mono text-[9px] text-destructive/90 leading-tight">
                        {cap.reason_unavailable}
                      </span>
                    ) : null}
                  </button>
                );
              })}
            </div>
          </div>
          <div className="space-y-1.5">
            <label className="block text-[12px] text-muted-foreground">
              Name (optional)
            </label>
            <input
              type="text"
              aria-label="Sandbox name"
              value={sandboxName}
              onChange={(e) =>
                setSandboxName(
                  e.target.value
                    .toLowerCase()
                    .replace(/[^a-z0-9-]+/g, '-')
                    .replace(/-{2,}/g, '-')
                    .slice(0, 63),
                )
              }
              placeholder="sbx-prod-api-01"
              className="h-9 w-full border border-border bg-background px-3 font-mono text-[12.5px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
            />
          </div>

          <div className="space-y-1.5">
            <div className="flex items-center justify-between">
              <label className="block text-[12px] text-muted-foreground">
                Quantity (bulk create)
              </label>
              <div className="flex items-center gap-1">
                {[1, 2, 3, 5, 10].map((qty) => (
                  <button
                    key={qty}
                    type="button"
                    onClick={() => setCountInput(String(qty))}
                    className={cn(
                      'px-1.5 py-0.5 text-[10px] font-mono border transition-colors',
                      count === qty
                        ? 'border-primary bg-selected text-selected-foreground'
                        : 'border-border text-muted-foreground hover:text-foreground',
                    )}
                  >
                    {qty}x
                  </button>
                ))}
              </div>
            </div>
            <input
              type="number"
              aria-label="Quantity of sandboxes to create"
              min={1}
              max={20}
              value={countInput}
              onChange={(e) => setCountInput(e.target.value)}
              className="h-9 w-full border border-border bg-background px-3 font-mono text-[12.5px] text-foreground focus:border-primary focus:outline-none"
            />
          </div>

          <div className="space-y-2">
            <label className="block text-[12px] text-muted-foreground">
              Type
            </label>
            <div className="grid grid-cols-3 gap-2">
              {PRESETS.map((preset) => {
                const selected = preset.vcpus === vcpus;
                return (
                  <button
                    key={preset.vcpus}
                    type="button"
                    onClick={() => {
                      memoryTouchedRef.current = true;
                      setVcpus(preset.vcpus);
                      setMemoryMbInput(String(preset.defaultMemoryMb));
                    }}
                    className={cn(
                      'flex flex-col items-center justify-center border py-2.5 px-1.5 text-center transition-colors',
                      selected
                        ? 'border-primary bg-selected text-selected-foreground'
                        : 'border-border bg-background text-foreground hover:border-foreground/40',
                    )}
                  >
                    <span className="text-[12px] font-medium leading-tight">
                      {preset.label}
                    </span>
                    <span className="mt-1 text-[10px] text-muted-foreground leading-tight">
                      {preset.vcpus} vCPU · {formatMemory(preset.defaultMemoryMb)}
                    </span>
                  </button>
                );
              })}
            </div>
          </div>

          <div className="grid grid-cols-2 gap-3">
            <div className="space-y-1.5">
              <label className="block text-[12px] text-muted-foreground">
                Memory (MB)
              </label>
              <input
                type="number"
                aria-label="Memory in megabytes"
                min={minMemoryMb}
                step={runtime === 'podman' ? 64 : 128}
                value={memoryMbInput}
                onChange={(e) => {
                  memoryTouchedRef.current = true;
                  setMemoryMbInput(e.target.value);
                }}
                className="h-9 w-full border border-border bg-background px-3 font-mono text-[12.5px] text-foreground focus:border-primary focus:outline-none"
              />
            </div>
            <div className="space-y-1.5">
              <div className="flex items-center justify-between">
                <label className="block text-[12px] text-muted-foreground">
                  Disk size
                </label>
                <div className="flex items-center gap-1">
                  {[10, 20, 50, 100].map((preset) => (
                    <button
                      key={preset}
                      type="button"
                      onClick={() => setDiskGbInput(String(preset))}
                      className={cn(
                        'px-1.5 py-0.5 text-[10px] font-mono border transition-colors',
                        diskGb === preset
                          ? 'border-primary bg-selected text-selected-foreground'
                          : 'border-border text-muted-foreground hover:text-foreground',
                      )}
                    >
                      {preset}G
                    </button>
                  ))}
                </div>
              </div>
              <div className="relative">
                <input
                  type="number"
                  aria-label="Disk size in GB"
                  min={minDiskGb}
                  max={2048}
                  value={diskGbInput}
                  onChange={(e) => setDiskGbInput(e.target.value)}
                  className="h-9 w-full border border-border bg-background px-3 pr-8 font-mono text-[12.5px] text-foreground focus:border-primary focus:outline-none"
                />
                <span className="pointer-events-none absolute right-2.5 top-1/2 -translate-y-1/2 font-mono text-xs text-muted-foreground">
                  GB
                </span>
              </div>
            </div>
          </div>

          {runtime === 'firecracker' && (templates.length > 0 || availableImages.length > 1) && (
            <div className="space-y-1.5">
              <label className="block text-[12px] text-muted-foreground">
                {templates.length > 0 ? 'Snapshot / Image (optional)' : 'Sandbox image'}
              </label>
              <div className="relative">
                <select
                  aria-label="Sandbox snapshot"
                  value={fromSource}
                  onChange={(e) => {
                    const val = e.target.value;
                    setFromSource(val);
                    if (val.startsWith('img:')) {
                      setSelectedImage(val.slice(4));
                    } else if (val === 'fresh') {
                      setSelectedImage(defaultImageName);
                    }
                  }}
                  className="h-9 w-full appearance-none border border-border bg-background px-3 pr-8 text-[12.5px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="fresh">
                    Fresh Ubuntu 24.04 LTS ({defaultImageName})
                  </option>
                  {availableImages
                    .filter((img) => img.name !== defaultImageName)
                    .map((img) => (
                      <option key={`img-${img.name}`} value={`img:${img.name}`}>
                        Image: {img.description ? `${img.description} (${img.name})` : img.name}
                      </option>
                    ))}
                  {templates.map((tpl) => (
                    <option key={`tpl-${tpl.id}`} value={`tpl:${tpl.name}`}>
                      Snapshot: {tpl.name}
                    </option>
                  ))}
                </select>
                <ChevronDown className="pointer-events-none absolute right-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
              </div>
            </div>
          )}

          {runtime === 'qemu' && (
            <div className="space-y-3 border border-border bg-muted/15 p-3">
              <div className="space-y-1.5">
                <label className="block text-[12px] text-muted-foreground">
                  Cloud image
                </label>
                <input
                  type="text"
                  aria-label="QEMU cloud image"
                  value={qemuImage}
                  onChange={(e) => setQemuImage(e.target.value)}
                  placeholder="ubuntu-24.04-cloudimg"
                  className="h-9 w-full border border-border bg-background px-3 font-mono text-[12px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                />
              </div>
              <div className="space-y-1.5">
                <label className="block text-[12px] text-muted-foreground">
                  ISO path (optional)
                </label>
                <input
                  type="text"
                  aria-label="QEMU ISO path"
                  value={qemuIsoPath}
                  onChange={(e) => setQemuIsoPath(e.target.value)}
                  placeholder="/var/lib/compute/images/installer.iso"
                  className="h-9 w-full border border-border bg-background px-3 font-mono text-[12px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                />
              </div>
              <label className="flex items-center gap-2 text-[12px] text-foreground cursor-pointer select-none">
                <input
                  type="checkbox"
                  checked={qemuUefi}
                  onChange={(e) => setQemuUefi(e.target.checked)}
                  className="h-3.5 w-3.5 accent-primary cursor-pointer"
                />
                <span>Enable UEFI boot (OVMF)</span>
              </label>
            </div>
          )}

          {runtime === 'podman' && (
            <div className="space-y-3 border border-border bg-muted/15 p-3">
              <div className="space-y-1.5">
                <label className="block text-[12px] text-muted-foreground">
                  OCI image
                </label>
                <input
                  type="text"
                  aria-label="Container OCI image"
                  value={podmanImage}
                  onChange={(e) => setPodmanImage(e.target.value)}
                  placeholder="ubuntu:24.04"
                  className="h-9 w-full border border-border bg-background px-3 font-mono text-[12px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                />
                <div className="flex flex-wrap gap-1 pt-0.5">
                  {PODMAN_QUICK_IMAGES.map((img) => (
                    <button
                      key={img}
                      type="button"
                      onClick={() => setPodmanImage(img)}
                      className={cn(
                        'border px-1.5 py-0.5 font-mono text-[10px] transition-colors',
                        podmanImage === img
                          ? 'border-primary bg-selected text-selected-foreground'
                          : 'border-border bg-background text-muted-foreground hover:text-foreground',
                      )}
                    >
                      {img}
                    </button>
                  ))}
                </div>
              </div>
              <div className="space-y-1.5">
                <label className="block text-[12px] text-muted-foreground">
                  Command override (optional)
                </label>
                <input
                  type="text"
                  aria-label="Container command"
                  value={podmanCmd}
                  onChange={(e) => setPodmanCmd(e.target.value)}
                  placeholder="e.g. redis-server --appendonly yes"
                  className="h-9 w-full border border-border bg-background px-3 font-mono text-[12px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                />
              </div>
            </div>
          )}

          <div className="space-y-1.5">
            <label className="block text-[12px] text-muted-foreground">
              Placement
            </label>
            <div className="grid grid-cols-3 gap-1.5">
              {(
                [
                  { id: 'auto', label: 'Auto (Scheduler)' },
                  { id: 'pool', label: 'Pool' },
                  { id: 'worker', label: 'Worker Node' },
                ] as const
              ).map((opt) => (
                <button
                  key={opt.id}
                  type="button"
                  onClick={() => setPlacementMode(opt.id)}
                  className={cn(
                    'h-8 border px-2 text-[11px] font-medium transition-colors',
                    placementMode === opt.id
                      ? 'border-primary bg-selected text-selected-foreground'
                      : 'border-border bg-background text-muted-foreground hover:text-foreground',
                  )}
                >
                  {opt.label}
                </button>
              ))}
            </div>

            {placementMode === 'pool' && (
              <div className="relative pt-1">
                <select
                  aria-label="Placement pool"
                  value={selectedPoolId}
                  onChange={(e) => setSelectedPoolId(e.target.value)}
                  className="h-9 w-full appearance-none border border-border bg-background px-3 pr-8 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="">Select pool (default)</option>
                  {pools.map((pool) => (
                    <option key={pool.id} value={pool.name || pool.id}>
                      {pool.name} ({workers.filter((w) => w.pool_id === (pool.name || pool.id)).length} nodes)
                    </option>
                  ))}
                </select>
                <ChevronDown className="pointer-events-none absolute right-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
              </div>
            )}

            {placementMode === 'worker' && (
              <div className="space-y-1.5 pt-1">
                <div className="relative">
                  <select
                    aria-label="Placement worker node"
                    value={selectedWorkerId}
                    onChange={(e) => setSelectedWorkerId(e.target.value)}
                    className="h-9 w-full appearance-none border border-border bg-background px-3 pr-8 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                  >
                    <option value="">Select worker node…</option>
                    {workers.map((node) => {
                      const allocVcpus = node.allocated_vcpus || node.total_vcpus || 0;
                      const allocMem = node.allocated_mem_mb || node.total_mem_mb || 0;
                      const usedVcpus = node.used_vcpus ?? 0;
                      const usedMem = node.used_mem_mb ?? 0;
                      return (
                        <option key={node.id} value={node.id}>
                          {node.name} [{node.pool_id}] · {node.status} · {usedVcpus}/{allocVcpus} vCPU · {formatMemory(Math.max(0, allocMem - usedMem))} free
                        </option>
                      );
                    })}
                  </select>
                  <ChevronDown className="pointer-events-none absolute right-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                </div>
                {selectedWorker && (
                  <div className="border border-border bg-muted/20 px-2.5 py-1.5 font-mono text-[10.5px] text-muted-foreground">
                    Node {selectedWorker.name} ({selectedWorker.status}):{' '}
                    {selectedWorker.used_vcpus ?? 0}/{selectedWorker.allocated_vcpus || selectedWorker.total_vcpus} vCPU ·{' '}
                    {formatMemory(selectedWorker.used_mem_mb ?? 0)}/{formatMemory(selectedWorker.allocated_mem_mb || selectedWorker.total_mem_mb)} RAM ·{' '}
                    {Math.round((selectedWorker.used_disk_mb ?? 0) / 1024)}/{Math.round((selectedWorker.allocated_disk_mb || selectedWorker.total_disk_mb) / 1024)} GB Disk
                  </div>
                )}
              </div>
            )}
          </div>

          <div className="space-y-1.5">
            <label className="block text-[12px] text-muted-foreground">
              SSH key
            </label>
            <div className="relative">
              <select
                aria-label="SSH key"
                value={sshKeyId}
                onChange={(e) => setSshKeyId(e.target.value)}
                className="h-9 w-full appearance-none border border-border bg-background px-3 pr-8 text-[12.5px] text-foreground focus:border-primary focus:outline-none"
              >
                <option value="">
                  {defaultKey
                    ? `Default: ${defaultKey.name} (added automatically)`
                    : 'Account-wide keys only'}
                </option>
                {defaultKey ? (
                  <option value="none">No account key</option>
                ) : null}
                {sshKeys.map((key) => (
                  <option key={key.id} value={key.id}>
                    {key.name}
                    {key.all_sandboxes ? ' (all sandboxes)' : ''}
                  </option>
                ))}
              </select>
              <ChevronDown className="pointer-events-none absolute right-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
            </div>
            <p className="text-[10.5px] text-muted-foreground">
              {defaultKey
                ? `Your default key "${defaultKey.name}" is embedded automatically. Choose another key, or "No account key", to override.`
                : 'Add a default key from Account SSH Keys and it will be embedded automatically here. Keys marked "all sandboxes" are always embedded.'}
            </p>
          </div>

          <div className="space-y-1.5">
            <label className="block text-[12px] text-muted-foreground">
              SSH password (optional)
            </label>
            <input
              type="password"
              aria-label="SSH password"
              autoComplete="new-password"
              value={sshPassword}
              onChange={(e) => setSshPassword(e.target.value)}
              placeholder="Leave blank for public-key-only access"
              className="h-9 w-full border border-border bg-background px-3 font-mono text-[12.5px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
            />
            <p className="text-[10.5px] text-muted-foreground">
              Minimum 8 characters. Applied to the compute and root accounts. If
              left blank, password login is disabled.
            </p>
          </div>

          <div className="space-y-2">
            <label className="block text-[12px] text-muted-foreground">
              Network
            </label>
            <div className="grid grid-cols-2 gap-2">
              <button
                type="button"
                onClick={() => {
                  setNetworkMode('isolated');
                  setSelectedNetworkId('');
                }}
                className={cn(
                  'flex flex-col items-start border px-3 py-2 text-left transition-colors',
                  networkMode === 'isolated'
                    ? 'border-primary bg-selected text-selected-foreground'
                    : 'border-border bg-background text-foreground hover:border-foreground/40',
                )}
              >
                <span className="text-[12px] font-medium leading-tight">
                  Isolated (Default)
                </span>
                <span className="mt-1 text-[10px] text-muted-foreground leading-tight">
                  Default sandbox networking
                </span>
              </button>
              <button
                type="button"
                onClick={() => setNetworkMode('shared')}
                className={cn(
                  'flex flex-col items-start border px-3 py-2 text-left transition-colors',
                  networkMode === 'shared'
                    ? 'border-primary bg-selected text-selected-foreground'
                    : 'border-border bg-background text-foreground hover:border-foreground/40',
                )}
              >
                <span className="flex items-center gap-1 text-[12px] font-medium leading-tight">
                  <Network className="h-3 w-3" />
                  <span>Shared Subnet</span>
                </span>
                <span className="mt-1 text-[10px] text-muted-foreground leading-tight">
                  Attach to a named virtual overlay network
                </span>
              </button>
            </div>

            {networkMode === 'isolated' ? (
              <div className="grid grid-cols-2 gap-2 pt-1">
                <button
                  type="button"
                  onClick={() => setNetworkIsolation('account')}
                  className={cn(
                    'flex flex-col items-start border px-2.5 py-1.5 text-left transition-colors',
                    networkIsolation === 'account'
                      ? 'border-primary bg-selected/60 text-selected-foreground'
                      : 'border-border bg-background text-muted-foreground hover:text-foreground',
                  )}
                >
                  <span className="text-[11px] font-medium leading-tight">
                    Account sandboxes
                  </span>
                  <span className="mt-0.5 text-[9.5px] text-muted-foreground leading-tight">
                    Reach non-isolated account sandboxes
                  </span>
                </button>
                <button
                  type="button"
                  onClick={() => setNetworkIsolation('isolated')}
                  className={cn(
                    'flex flex-col items-start border px-2.5 py-1.5 text-left transition-colors',
                    networkIsolation === 'isolated'
                      ? 'border-primary bg-selected/60 text-selected-foreground'
                      : 'border-border bg-background text-muted-foreground hover:text-foreground',
                  )}
                >
                  <span className="text-[11px] font-medium leading-tight">
                    Strictly isolated
                  </span>
                  <span className="mt-0.5 text-[9.5px] text-muted-foreground leading-tight">
                    Blocked from other sandboxes
                  </span>
                </button>
              </div>
            ) : (
              <div className="space-y-2 pt-1">
                <div className="flex items-center gap-2">
                  <div className="relative flex-1">
                    <select
                      aria-label="Shared network"
                      value={selectedNetworkId}
                      onChange={(e) => setSelectedNetworkId(e.target.value)}
                      className="h-9 w-full appearance-none border border-border bg-background px-3 pr-8 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                    >
                      <option value="">Select shared network…</option>
                      {networks.map((net) => (
                        <option key={net.id} value={net.id}>
                          {net.name} ({net.cidr})
                        </option>
                      ))}
                    </select>
                    <ChevronDown className="pointer-events-none absolute right-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                  </div>
                  <button
                    type="button"
                    onClick={() => {
                      setCreateNetOpen((v) => !v);
                      setCreateNetError(null);
                    }}
                    className="inline-flex h-9 shrink-0 items-center gap-1 border border-border bg-background px-2.5 text-[11px] font-medium text-foreground hover:border-primary transition-colors"
                  >
                    <Plus className="h-3 w-3" />
                    <span>Create Network</span>
                  </button>
                </div>

                {createNetOpen && (
                  <div className="space-y-2 border border-border bg-muted/20 p-2.5">
                    <div className="grid grid-cols-2 gap-2">
                      <input
                        type="text"
                        aria-label="New network name"
                        autoCapitalize="none"
                        autoCorrect="off"
                        spellCheck={false}
                        value={newNetName}
                        onChange={(e) => {
                          setNewNetName(e.target.value);
                          if (createNetError) setCreateNetError(null);
                        }}
                        onKeyDown={handleCreateNetworkKeyDown}
                        placeholder="app-mesh"
                        className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[11.5px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                      />
                      <input
                        type="text"
                        aria-label="New network CIDR"
                        autoCapitalize="none"
                        autoCorrect="off"
                        spellCheck={false}
                        value={newNetCidr}
                        onChange={(e) => {
                          setNewNetCidr(e.target.value);
                          if (createNetError) setCreateNetError(null);
                        }}
                        onKeyDown={handleCreateNetworkKeyDown}
                        placeholder="10.42.0.0/24 (optional)"
                        className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[11.5px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
                      />
                    </div>
                    <p className="text-[10px] text-muted-foreground leading-snug">
                      Lowercase letters, numbers, and hyphens. Leave CIDR blank to auto-allocate a /24.
                    </p>
                    {createNetError && (
                      <p role="alert" className="text-[11px] text-destructive leading-snug">
                        {createNetError}
                      </p>
                    )}
                    <div className="flex justify-end gap-1.5">
                      <button
                        type="button"
                        onClick={() => {
                          setCreateNetOpen(false);
                          setCreateNetError(null);
                        }}
                        className="h-7 border border-border px-2.5 text-[11px] text-muted-foreground hover:text-foreground"
                      >
                        Cancel
                      </button>
                      <button
                        type="button"
                        disabled={creatingNet || !newNetName.trim()}
                        onClick={() => void handleCreateNetwork()}
                        className="h-7 bg-primary px-2.5 text-[11px] font-medium text-primary-foreground hover:bg-primary-hover disabled:opacity-50"
                      >
                        {creatingNet ? 'Creating…' : 'Create'}
                      </button>
                    </div>
                  </div>
                )}
              </div>
            )}
          </div>

          <div className="space-y-1.5">
            <div className="flex items-center justify-between">
              <label className="block text-[12px] text-muted-foreground">
                Startup script (bash, optional)
              </label>
              <label
                htmlFor="startup-script-upload"
                className="cursor-pointer text-[10.5px] font-mono text-primary hover:underline"
              >
                Upload .sh file
                <input
                  id="startup-script-upload"
                  type="file"
                  accept=".sh,text/x-sh,text/plain"
                  className="hidden"
                  onChange={(e) => {
                    const file = e.target.files?.[0];
                    if (file) {
                      const reader = new FileReader();
                      reader.onload = (evt) => {
                        const content = evt.target?.result;
                        if (typeof content === 'string') {
                          setStartupScript(content);
                        }
                      };
                      reader.readAsText(file);
                    }
                  }}
                />
              </label>
            </div>
            <textarea
              aria-label="Startup script (bash)"
              value={startupScript}
              onChange={(e) => setStartupScript(e.target.value)}
              placeholder={`#!/bin/bash\n# Per-sandbox startup script executed in bash on boot\necho "Booted at $(date)" > /var/log/startup.log`}
              rows={4}
              className="w-full border border-border bg-background p-2.5 font-mono text-[11px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
            />
            <p className="text-[10.5px] text-muted-foreground">
              Per-sandbox bash script executed inside the sandbox upon startup (saved at /var/lib/compute/startup-script.sh).
            </p>
          </div>

          <div className="space-y-1.5">
            <label className="block text-[12px] text-muted-foreground">
              Command on build (optional)
            </label>
            <input
              type="text"
              aria-label="Command on build"
              value={buildCommand}
              onChange={(e) => setBuildCommand(e.target.value)}
              placeholder="e.g. uname -a && echo ready > /ready.txt"
              className="h-9 w-full border border-border bg-background px-3 font-mono text-[12px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
            />
            <p className="text-[10.5px] text-muted-foreground">
              Automatically executes inside the sandbox upon initial creation and boot.
            </p>
          </div>

          <div className="flex items-center gap-2 pt-1 pb-1">
            <input
              id="enable-protection"
              type="checkbox"
              checked={protectedVM}
              onChange={(e) => setProtectedVM(e.target.checked)}
              className="h-3.5 w-3.5 accent-primary cursor-pointer"
            />
            <label
              htmlFor="enable-protection"
              className="text-[12px] text-foreground cursor-pointer select-none flex items-center gap-1.5"
            >
              <Shield className="h-3.5 w-3.5 text-primary" />
              <span>Enable deletion protection</span>
            </label>
          </div>

          <div className="space-y-1 text-[11px] text-muted-foreground">
            {stats?.host_memory_available_mb ? (
              <p>
                Host headroom: {formatMemory(stats.host_memory_available_mb)} available
                {stats.host_cpus ? ` across ${stats.host_cpus} vCPU` : ''}.
              </p>
            ) : null}
            {willQueue ? (
              <p className="flex items-start gap-1.5 text-amber-400">
                <AlertTriangle className="mt-0.5 h-3 w-3 shrink-0" />
                Requested memory exceeds current headroom. The sandbox will be
                queued until capacity frees up.
              </p>
            ) : null}
          </div>

          <div className="border-t border-border pt-3 space-y-2.5">
            <div className="flex items-center justify-between gap-2 border border-border bg-muted/20 px-2.5 py-1.5">
              <div className="flex items-center gap-1.5 min-w-0">
                <Terminal className="h-3 w-3 shrink-0 text-muted-foreground" />
                <code
                  className="truncate font-mono text-[10.5px] text-muted-foreground"
                  title={cliCommand}
                >
                  {cliCommand}
                </code>
              </div>
              <CopyButton
                value={cliCommand}
                label="Copy CLI command"
                className="h-6 w-6 shrink-0"
              />
            </div>

            <div className="flex justify-end">
              <button
                type="submit"
                className="flex h-9 items-center gap-2 bg-primary hover:bg-primary-hover px-4 text-[13px] font-medium text-primary-foreground transition-colors disabled:opacity-50"
              >
                <Play className="h-3 w-3 fill-current" />
                <span>
                  {count > 1 ? `Create ${count} sandboxes` : 'Create'}
                </span>
              </button>
            </div>
          </div>
        </form>
      </div>
    </div>
  );
}
