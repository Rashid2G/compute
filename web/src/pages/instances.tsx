import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  ArrowRightLeft,
  Camera,
  Check,
  ChevronDown,
  ChevronUp,
  Copy,
  Cpu,
  ExternalLink,
  Globe,
  HardDrive,
  HelpCircle,
  Loader2,
  Maximize2,
  Minimize2,
  MoreHorizontal,
  Network,
  Pause,
  Play,
  Plus,
  RotateCcw,
  Scaling,
  Server,
  Shield,
  SlidersHorizontal,
  Square,
  Terminal,
  Trash2,
  Unplug,
  X,
} from 'lucide-react';
import { toast } from 'sonner';

import { resolveQueuedTask } from '@/lib/queued-task';

import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog';
import { BulkDeleteVMDialog } from '@/components/bulk-delete-vm-dialog';
import { CloneVMDialog } from '@/components/clone-vm-dialog';
import { CopyButton } from '@/components/copy-button';
import { CreateSnapshotDialog } from '@/components/create-snapshot-dialog';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu';
import { SandboxOptionsDialog } from '@/components/sandbox-options-dialog';
import { SSHTerminal, type SSHTerminalHandle } from '@/components/ssh-terminal';
import { UnprotectVMDialog } from '@/components/unprotect-vm-dialog';
import { api, errorMessage } from '@/lib/api';
import { formatMemory, formatRelativeTime } from '@/lib/format';
import { primarySandboxAddress, sandboxAccess } from '@/lib/sandbox-access';
import { openSSHTerminalWindow } from '@/lib/terminal';
import type {
  AuditEventRecord,
  NetworkResponse,
  OperationRecord,
  PortForwardRecord,
  VM,
  VolumeRecord,
  WorkerNodeRecord,
  WorkerPoolRecord,
} from '@/lib/types';
import { cn } from '@/lib/utils';

interface InstancesPageProps {
  vms: VM[];
  workers?: WorkerNodeRecord[];
  pools?: WorkerPoolRecord[];
  networks?: NetworkResponse[];
  volumes?: VolumeRecord[];
  portForwards?: PortForwardRecord[];
  events?: AuditEventRecord[];
  isLoading: boolean;
  isAdmin?: boolean;
  onNew: () => void;
  onRun: (vm: VM) => void;
  onStop: (vm: VM) => void;
  onSnapshot: (vm: VM) => void;
  onResume: (vm: VM) => void;
  onDelete: (vm: VM) => void;
  onBulkDelete?: (ids: string[]) => Promise<void>;
  onInspect: (vm: VM) => void;
  onConsole?: (vm: VM) => void;
  onRefresh?: () => void | Promise<void>;
}

function getRuntimeMeta(runtime?: string): {
  label: string;
  title: string;
  className: string;
} {
  const kind = (runtime || 'firecracker').toLowerCase();
  if (kind === 'qemu') {
    return {
      label: 'QEMU',
      title: 'QEMU Full VM',
      className: 'border-violet-500/40 bg-violet-500/10 text-violet-300',
    };
  }
  if (kind === 'podman') {
    return {
      label: 'Podman',
      title: 'Podman Container',
      className: 'border-cyan-500/40 bg-cyan-500/10 text-cyan-300',
    };
  }
  return {
    label: 'FC',
    title: 'Firecracker MicroVM',
    className: 'border-border bg-muted/40 text-muted-foreground',
  };
}

function openConsoleWindow(vmId: string): Window | null {
  const url = `${window.location.origin}${window.location.pathname}#/terminal/${encodeURIComponent(vmId)}?mode=console`;
  const title = `compute_console_${vmId.replace(/[^a-zA-Z0-9_-]/g, '_')}`;
  const width = Math.min(1060, Math.max(800, window.screen.availWidth - 100));
  const height = Math.min(720, Math.max(520, window.screen.availHeight - 100));
  const left = Math.max(0, Math.round((window.screen.availWidth - width) / 2));
  const top = Math.max(0, Math.round((window.screen.availHeight - height) / 2));
  const features = [
    `width=${width}`,
    `height=${height}`,
    `left=${left}`,
    `top=${top}`,
    'menubar=no',
    'toolbar=no',
    'location=no',
    'status=no',
    'resizable=yes',
    'scrollbars=no',
  ].join(',');
  const win = window.open(url, title, features);
  if (win) win.focus();
  return win;
}

const DEFAULT_DISK_MB = 20480; // 20 GB

function isVisibleSandbox(vm: VM): boolean {
  if (vm.owner_id === 'jobs') return false;
  if (vm.name?.startsWith('job-')) return false;
  return true;
}

function deriveTierType(vcpus: number): 'micro' | 'small' | 'medium' | 'large' {
  if (vcpus <= 1) return 'micro';
  if (vcpus <= 2) return 'small';
  if (vcpus <= 4) return 'medium';
  return 'large';
}

function deriveTierLabel(vcpus: number, memoryMb: number): string {
  const tier = deriveTierType(vcpus);
  const ram =
    memoryMb >= 1024
      ? `${Number.isInteger(memoryMb / 1024) ? memoryMb / 1024 : (memoryMb / 1024).toFixed(1)}G`
      : `${memoryMb}M`;
  return `${tier} (${vcpus}c/${ram})`;
}

export function InstancesPage({
  vms: rawVMs,
  workers = [],
  pools = [],
  networks = [],
  volumes: propVolumes,
  portForwards: propPortForwards,
  isLoading,
  isAdmin = false,
  onNew,
  onRun,
  onStop,
  onSnapshot,
  onResume,
  onDelete,
  onBulkDelete,
  onInspect,
  onRefresh,
}: InstancesPageProps) {
  const vms = useMemo(() => rawVMs.filter(isVisibleSandbox), [rawVMs]);

  const networkNameById = useMemo(() => {
    const map: Record<string, string> = {};
    for (const n of networks) {
      map[n.id] = n.name;
      map[n.name] = n.name;
    }
    return map;
  }, [networks]);

  // Track selected sandbox & persisted terminal session VM IDs across row clicks
  const [selectedVMId, setSelectedVMId] = useState<string | null>(null);
  const [persistedTerminalVMIds, setPersistedTerminalVMIds] = useState<string[]>([]);
  const [panelMode, setPanelMode] = useState<'docked' | 'expanded' | 'minimized'>('docked');
  const [drawerHeight, setDrawerHeight] = useState<number>(360);
  const [isResizingDrawer, setIsResizingDrawer] = useState(false);

  const selectSandbox = useCallback((id: string) => {
    setSelectedVMId(id);
    setPersistedTerminalVMIds((prev) => (prev.includes(id) ? prev : [...prev, id]));
    setPanelMode((prev) => (prev === 'minimized' ? 'docked' : prev));
  }, []);

  const closeTerminalTab = useCallback(
    (id: string) => {
      setPersistedTerminalVMIds((prev) => {
        const next = prev.filter((item) => item !== id);
        if (selectedVMId === id) {
          const idx = prev.indexOf(id);
          const fallback = next[Math.min(idx, next.length - 1)] ?? null;
          setSelectedVMId(fallback);
          if (!fallback) {
            setPanelMode('docked');
          }
        }
        return next;
      });
    },
    [selectedVMId],
  );

  const closeDetailPanel = useCallback(() => {
    setSelectedVMId(null);
    setPanelMode('docked');
  }, []);

  const handleDrawerResizeStart = useCallback(
    (e: React.PointerEvent<HTMLDivElement>) => {
      if (panelMode !== 'docked') return;
      e.preventDefault();
      const startY = e.clientY;
      const startHeight = drawerHeight;
      setIsResizingDrawer(true);

      const onPointerMove = (moveEvent: PointerEvent) => {
        const delta = startY - moveEvent.clientY;
        const maxHeight = Math.max(320, window.innerHeight - 160);
        const nextHeight = Math.min(maxHeight, Math.max(200, startHeight + delta));
        setDrawerHeight(nextHeight);
      };

      const onPointerUp = () => {
        setIsResizingDrawer(false);
        window.removeEventListener('pointermove', onPointerMove);
        window.removeEventListener('pointerup', onPointerUp);
      };

      window.addEventListener('pointermove', onPointerMove);
      window.addEventListener('pointerup', onPointerUp);
    },
    [drawerHeight, panelMode],
  );

  useEffect(() => {
    if (panelMode !== 'expanded') return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      const target = e.target as HTMLElement | null;
      if (target?.closest('.xterm')) return;
      setPanelMode('docked');
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [panelMode]);

  const workerNameById = useMemo(() => {
    const map: Record<string, string> = {};
    for (const w of workers) {
      map[w.id] = w.name;
    }
    return map;
  }, [workers]);

  const [search, setSearch] = useState('');
  const [stateFilter, setStateFilter] = useState<string>('all');
  const [snapshotFilter, setSnapshotFilter] = useState<string>('all');
  const [typeFilter, setTypeFilter] = useState<string>('all');
  const [selectedIds, setSelectedIds] = useState<string[]>([]);
  const [bulkDeleteOpen, setBulkDeleteOpen] = useState(false);
  const [unprotectOpen, setUnprotectOpen] = useState(false);
  const [unprotectTargets, setUnprotectTargets] = useState<VM[]>([]);
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const [cloneTarget, setCloneTarget] = useState<VM | null>(null);
  const [snapshotTarget, setSnapshotTarget] = useState<VM | null>(null);
  const [optionsTarget, setOptionsTarget] = useState<VM | null>(null);
  const [stopConfirmTargets, setStopConfirmTargets] = useState<VM[] | null>(null);

  // Selected sandbox detail view state
  const [terminalUser, setTerminalUser] = useState<'compute' | 'root'>('compute');
  const terminalRef = useRef<SSHTerminalHandle | null>(null);
  const [restartingId, setRestartingId] = useState<string | null>(null);

  // Resize modal state (provisions resized clone via POST /api/v1/vms/{id}/clone)
  const [resizeTarget, setResizeTarget] = useState<VM | null>(null);
  const [resizeName, setResizeName] = useState('');
  const [resizeVcpus, setResizeVcpus] = useState(2);
  const [resizeMemoryMb, setResizeMemoryMb] = useState(2048);
  const [resizeDiskGb, setResizeDiskGb] = useState(20);
  const [resizeAutoStart, setResizeAutoStart] = useState(true);

  // Migrate modal state
  const [migrateTarget, setMigrateTarget] = useState<VM | null>(null);
  const [migrateWorkerId, setMigrateWorkerId] = useState('');
  const [migratePoolId, setMigratePoolId] = useState('');
  const [migrateStart, setMigrateStart] = useState(false);

  // Detail cards state: Volumes & Port Forwards
  const [volumes, setVolumes] = useState<VolumeRecord[]>(propVolumes || []);
  const [volumesLoading, setVolumesLoading] = useState(false);
  const [attachVolumeId, setAttachVolumeId] = useState('');

  const [portForwards, setPortForwards] = useState<PortForwardRecord[]>(
    propPortForwards || [],
  );
  const [forwardsLoading, setForwardsLoading] = useState(false);
  const [addForwardOpen, setAddForwardOpen] = useState(false);
  const [fwGuestPort, setFwGuestPort] = useState('8080');
  const [fwProtocol, setFwProtocol] = useState<'TCP' | 'HTTP/HTTPS'>('TCP');
  const [fwSubdomain, setFwSubdomain] = useState('');
  const [fwPublic, setFwPublic] = useState(true);

  useEffect(() => {
    if (propVolumes) setVolumes(propVolumes);
  }, [propVolumes]);

  useEffect(() => {
    if (propPortForwards) setPortForwards(propPortForwards);
  }, [propPortForwards]);

  const selectedVMs = useMemo(
    () => vms.filter((v) => selectedIds.includes(v.id)),
    [vms, selectedIds],
  );

  const selectedVM = useMemo(
    () => vms.find((v) => v.id === selectedVMId) ?? null,
    [vms, selectedVMId],
  );

  const openTerminalTabs = useMemo(
    () =>
      persistedTerminalVMIds
        .map((id) => vms.find((v) => v.id === id))
        .filter((vm): vm is VM => Boolean(vm)),
    [persistedTerminalVMIds, vms],
  );

  const liveOptionsTarget = useMemo(
    () =>
      optionsTarget
        ? vms.find((v) => v.id === optionsTarget.id) ?? optionsTarget
        : null,
    [vms, optionsTarget],
  );

  const selectedAccess = useMemo(() => sandboxAccess(selectedVM), [selectedVM]);

  const filteredVMs = useMemo(() => {
    return vms.filter((vm) => {
      const q = search.trim().toLowerCase();
      const access = sandboxAccess(vm);
      const workerName = vm.worker_id ? workerNameById[vm.worker_id] : '';
      const matchable = [
        vm.name,
        vm.id,
        vm.internal_id,
        vm.ip_address,
        vm.hostname,
        vm.worker_id,
        workerName,
        vm.pool_id,
        access.url,
        access.sshHost,
      ]
        .filter(Boolean)
        .join(' ')
        .toLowerCase();
      const matchesSearch = !q || matchable.includes(q);

      const matchesState =
        stateFilter === 'all' || vm.status.toLowerCase() === stateFilter;

      const hasSnap = Boolean(vm.snapshot_path);
      const matchesSnapshot =
        snapshotFilter === 'all' ||
        (snapshotFilter === 'has-snapshot' && hasSnap) ||
        (snapshotFilter === 'no-snapshot' && !hasSnap);

      const tierType = deriveTierType(vm.vcpus);
      const matchesType = typeFilter === 'all' || tierType === typeFilter;

      return matchesSearch && matchesState && matchesSnapshot && matchesType;
    });
  }, [vms, search, stateFilter, snapshotFilter, typeFilter, workerNameById]);

  const allSelected =
    filteredVMs.length > 0 && selectedIds.length === filteredVMs.length;

  const toggleAll = () => {
    if (allSelected) {
      setSelectedIds([]);
    } else {
      setSelectedIds(filteredVMs.map((r) => r.id));
    }
  };

  const toggleRow = (id: string) => {
    setSelectedIds((prev) =>
      prev.includes(id) ? prev.filter((item) => item !== id) : [...prev, id],
    );
  };

  const copyText = (text: string) => {
    void navigator.clipboard.writeText(text);
    setCopiedId(text);
    toast.success(`Copied ${text}`);
    setTimeout(() => setCopiedId(null), 1500);
  };

  const hasPropVolumesRef = useRef(propVolumes !== undefined);
  const hasPropPortForwardsRef = useRef(propPortForwards !== undefined);
  hasPropVolumesRef.current = propVolumes !== undefined;
  hasPropPortForwardsRef.current = propPortForwards !== undefined;

  const loadSandboxConnectivity = useCallback(async (force = false) => {
    const needVolumes = force || !hasPropVolumesRef.current;
    const needForwards = force || !hasPropPortForwardsRef.current;
    if (!needVolumes && !needForwards) return;

    if (needVolumes) setVolumesLoading(true);
    if (needForwards) setForwardsLoading(true);
    const [volsRes, pfsRes] = await Promise.allSettled([
      needVolumes ? api.listVolumes() : Promise.resolve(null),
      needForwards ? api.listPortForwards() : Promise.resolve(null),
    ]);
    if (needVolumes && volsRes.status === 'fulfilled' && volsRes.value) {
      setVolumes(volsRes.value || []);
    }
    if (needForwards && pfsRes.status === 'fulfilled' && pfsRes.value) {
      setPortForwards(pfsRes.value || []);
    }
    setVolumesLoading(false);
    setForwardsLoading(false);
  }, []);

  const selectedVMKey = selectedVM?.id ?? null;

  useEffect(() => {
    if (!selectedVMKey) return;
    setAddForwardOpen(false);
    setAttachVolumeId('');
    void loadSandboxConnectivity(false);
  }, [selectedVMKey, loadSandboxConnectivity]);

  function openMigrateModal(vm: VM) {
    setMigrateTarget(vm);
    setMigrateWorkerId('');
    setMigratePoolId(vm.pool_id || '');
    setMigrateStart(vm.status === 'running');
  }

  function handleMigrateSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (!migrateTarget) return;
    const src = migrateTarget;
    const vmName = src.name || src.id;
    const payload = {
      target_worker_id: migrateWorkerId || undefined,
      target_pool_id: migratePoolId || undefined,
      start: migrateStart,
    };
    setMigrateTarget(null);

    const toastID = toast.loading(`Migrating sandbox ${vmName}…`);
    void api
      .migrateVM(src.id, payload)
      .then(async () => {
        toast.success(`Migrated sandbox ${vmName}`, { id: toastID });
        await onRefresh?.();
      })
      .catch((err) => {
        toast.error(`Migration failed for ${vmName}`, {
          id: toastID,
          description: errorMessage(err),
        });
      });
  }

  function openResizeModal(vm: VM) {
    setResizeTarget(vm);
    setResizeName(`${vm.name}-resized`);
    setResizeVcpus(vm.vcpus || 2);
    setResizeMemoryMb(vm.memory_mb || 2048);
    setResizeDiskGb(Math.max(1, Math.round((vm.disk_mb || DEFAULT_DISK_MB) / 1024)));
    setResizeAutoStart(vm.status === 'running');
  }

  async function handleResizeSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (!resizeTarget) return;
    const src = resizeTarget;
    const nextName =
      resizeName
        .trim()
        .toLowerCase()
        .replace(/[^a-z0-9-]+/g, '-')
        .replace(/^-+|-+$/g, '') || `${src.name}-resized`;
    setResizeTarget(null);

    const toastID = toast.loading(`Provisioning resized sandbox ${nextName}…`);
    try {
      const created = await api.cloneVM(src.id, {
        name: nextName,
        vcpus: resizeVcpus,
        memory_mb: resizeMemoryMb,
        disk_gb: resizeDiskGb,
        auto_start: resizeAutoStart,
      });
      toast.success(`Created resized sandbox ${created.name}`, { id: toastID });
      selectSandbox(created.id);
      await onRefresh?.();
    } catch (err) {
      toast.error(`Resize failed: ${errorMessage(err)}`, { id: toastID });
    }
  }

  async function handleRestartVM(vm: VM) {
    const vmName = vm.name || vm.id;
    setRestartingId(vm.id);
    const toastID = toast.loading(`Restarting ${vmName}…`);
    try {
      await api.restartVM(vm.id);
      toast.success(`${vmName} restarted`, { id: toastID });
      await onRefresh?.();
    } catch (err) {
      toast.error(`Could not restart ${vmName}: ${errorMessage(err)}`, {
        id: toastID,
      });
      await onRefresh?.();
    } finally {
      setRestartingId(null);
    }
  }

  async function handleAttachVolume(e: React.FormEvent) {
    e.preventDefault();
    if (!selectedVM || !attachVolumeId) return;
    const vol = volumes.find((v) => v.id === attachVolumeId);
    const toastID = toast.loading(`Attaching ${vol?.name || attachVolumeId}…`);
    try {
      await api.attachVolume(attachVolumeId, selectedVM.id);
      toast.success(`Attached ${vol?.name || attachVolumeId} to ${selectedVM.name}`, {
        id: toastID,
      });
      setAttachVolumeId('');
      await loadSandboxConnectivity(true);
    } catch (err) {
      toast.error(`Attach failed: ${errorMessage(err)}`, { id: toastID });
    }
  }

  async function handleDetachVolume(vol: VolumeRecord) {
    const toastID = toast.loading(`Detaching ${vol.name}…`);
    try {
      await api.detachVolume(vol.id);
      toast.success(`Detached ${vol.name}`, { id: toastID });
      await loadSandboxConnectivity(true);
    } catch (err) {
      toast.error(`Detach failed: ${errorMessage(err)}`, { id: toastID });
    }
  }

  async function handleAddPortForward(e: React.FormEvent) {
    e.preventDefault();
    if (!selectedVM) return;
    const guestPort = Number(fwGuestPort);
    if (!guestPort) {
      toast.error('A guest port is required');
      return;
    }
    const label = `:${guestPort}`;
    const toastID = toast.loading(`Adding port exposure ${label}…`);
    try {
      await api.createPortForward({
        guest_port: guestPort,
        vm_id: selectedVM.id,
        vm_name: selectedVM.name,
        protocol: fwProtocol,
        subdomain: fwSubdomain.trim() || undefined,
        public: fwPublic,
      });
      toast.success(`Exposed ${label}`, { id: toastID });
      setAddForwardOpen(false);
      setFwSubdomain('');
      await loadSandboxConnectivity(true);
    } catch (err) {
      toast.error(`Failed to add exposure: ${errorMessage(err)}`, { id: toastID });
    }
  }

  async function handleDeletePortForward(pf: PortForwardRecord) {
    const label = `:${pf.guest_port}`;
    const toastID = toast.loading(`Removing port exposure ${label}…`);
    try {
      await api.deletePortForward(pf.id);
      toast.success(`Removed port exposure ${label}`, { id: toastID });
      await loadSandboxConnectivity(true);
    } catch (err) {
      toast.error(`Failed to remove exposure: ${errorMessage(err)}`, { id: toastID });
    }
  }

  async function confirmStop() {
    const targets = stopConfirmTargets ?? [];
    if (targets.length === 0) return;
    setStopConfirmTargets(null);
    setSelectedIds((prev) =>
      prev.filter((id) => !targets.some((vm) => vm.id === id)),
    );
    if (targets.length === 1) {
      await Promise.resolve(onStop(targets[0])).catch(() => {});
      return;
    }
    const toastID = toast.loading(`Queueing stop for ${targets.length} sandboxes…`);
    try {
      const res = await api.bulkActionVMs({
        ids: targets.map((vm) => vm.id),
        action: 'stop',
        async: true,
      });
      if (res.status === 'queued') {
        toast.success(`Queued stop for ${res.queued ?? targets.length} sandboxes`, {
          id: toastID,
        });
        void resolveQueuedTask(res.task_id, toastID, { doneVerb: 'Stopped', noun: 'sandboxes' });
      } else if (res.failed.length > 0) {
        toast.warning(
          `Stopped ${res.succeeded.length} of ${res.requested} sandboxes`,
          { id: toastID, description: res.failed.map((f) => `${f.id}: ${f.error}`).join('; ') },
        );
      } else {
        toast.success(`Stopped ${res.succeeded.length} sandboxes`, { id: toastID });
      }
      await onRefresh?.();
    } catch (err) {
      toast.error(`Stop failed: ${errorMessage(err)}`, { id: toastID });
    }
  }

  async function handleBatchStart() {
    const toStart = selectedIds
      .map((id) => vms.find((v) => v.id === id))
      .filter((vm): vm is VM => !!vm && (vm.status === 'stopped' || vm.status === 'failed'));
    if (toStart.length === 0) {
      toast.info('None of the selected sandboxes can be started.');
      return;
    }
    setSelectedIds([]);
    if (toStart.length === 1) {
      await onRun(toStart[0]);
      return;
    }
    const toastID = toast.loading(`Queueing start for ${toStart.length} sandboxes…`);
    try {
      const res = await api.bulkActionVMs({
        ids: toStart.map((vm) => vm.id),
        action: 'start',
        async: true,
      });
      if (res.status === 'queued') {
        toast.success(`Queued start for ${res.queued ?? toStart.length} sandboxes`, {
          id: toastID,
        });
        void resolveQueuedTask(res.task_id, toastID, { doneVerb: 'Started', noun: 'sandboxes' });
      } else if (res.failed.length > 0) {
        toast.warning(
          `Started ${res.succeeded.length} of ${res.requested} sandboxes`,
          { id: toastID, description: res.failed.map((f) => `${f.id}: ${f.error}`).join('; ') },
        );
      } else {
        toast.success(`Started ${res.succeeded.length} sandboxes`, { id: toastID });
      }
      await onRefresh?.();
    } catch (err) {
      toast.error(`Start failed: ${errorMessage(err)}`, { id: toastID });
    }
  }

  function requestBatchStop() {
    const toStop = selectedIds
      .map((id) => vms.find((v) => v.id === id))
      .filter((vm): vm is VM => !!vm && (vm.status.startsWith('running') || vm.status === 'running'));
    if (toStop.length === 0) {
      toast.info('None of the selected sandboxes are running.');
      return;
    }
    setStopConfirmTargets(toStop);
  }

  async function handleBatchSnapshot() {
    const toSnap = selectedIds
      .map((id) => vms.find((v) => v.id === id))
      .filter((vm): vm is VM => !!vm && vm.status === 'running');
    if (toSnap.length === 0) {
      toast.info('Only running sandboxes can be snapshotted.');
      return;
    }
    setSelectedIds([]);
    if (toSnap.length === 1) {
      await onSnapshot(toSnap[0]);
      return;
    }
    const toastID = toast.loading(`Queueing pause/snapshot for ${toSnap.length} sandboxes…`);
    try {
      const res = await api.bulkActionVMs({
        ids: toSnap.map((vm) => vm.id),
        action: 'snapshot',
        async: true,
      });
      if (res.status === 'queued') {
        toast.success(`Queued pause for ${res.queued ?? toSnap.length} sandboxes`, {
          id: toastID,
        });
        void resolveQueuedTask(res.task_id, toastID, { doneVerb: 'Paused', noun: 'sandboxes' });
      } else if (res.failed.length > 0) {
        toast.warning(
          `Paused ${res.succeeded.length} of ${res.requested} sandboxes`,
          { id: toastID, description: res.failed.map((f) => `${f.id}: ${f.error}`).join('; ') },
        );
      } else {
        toast.success(`Paused ${res.succeeded.length} sandboxes`, { id: toastID });
      }
      await onRefresh?.();
    } catch (err) {
      toast.error(`Snapshot failed: ${errorMessage(err)}`, { id: toastID });
    }
  }

  async function handleBatchClone() {
    if (selectedIds.length === 0) return;
    const idsToClone = [...selectedIds];
    setSelectedIds([]);
    if (idsToClone.length === 1) {
      const id = idsToClone[0];
      const source = vms.find((v) => v.id === id);
      const cloneName = source
        ? `${source.name}-clone`
        : `sbx-clone-${id.slice(0, 6)}`;
      const toastID = toast.loading(`Cloning ${source?.name || id}…`);
      try {
        await api.cloneVM(id, {
          name: cloneName,
          vcpus: source?.vcpus || 2,
          memory_mb: source?.memory_mb,
        });
        toast.success(`Cloned ${cloneName}`, { id: toastID });
        await onRefresh?.();
      } catch (err) {
        toast.error(`Clone failed: ${errorMessage(err)}`, { id: toastID });
        await onRefresh?.();
      }
      return;
    }

    const toastID = toast.loading(`Queueing clone of ${idsToClone.length} sandboxes…`);
    try {
      const items = idsToClone.map((id) => {
        const source = vms.find((v) => v.id === id);
        const cloneName = source
          ? `${source.name}-clone`
          : `sbx-clone-${id.slice(0, 6)}`;
        return {
          source_id: id,
          name: cloneName,
          vcpus: source?.vcpus || 2,
          memory_mb: source?.memory_mb,
        };
      });
      const res = await api.bulkCloneVMs({ items, async: true });
      if (res.status === 'queued') {
        toast.success(`Queued clone of ${res.queued ?? idsToClone.length} sandboxes`, {
          id: toastID,
        });
        void resolveQueuedTask(res.task_id, toastID, { doneVerb: 'Cloned', noun: 'sandboxes' });
      } else if (res.failed.length > 0) {
        toast.warning(
          `Cloned ${res.succeeded.length} of ${res.requested} sandboxes`,
          { id: toastID, description: res.failed.map((f) => `${f.id}: ${f.error}`).join('; ') },
        );
      } else {
        toast.success(`Successfully cloned ${res.succeeded.length} sandboxes`, {
          id: toastID,
        });
      }
      await onRefresh?.();
    } catch (err) {
      toast.error(`Clone failed: ${errorMessage(err)}`, { id: toastID });
      await onRefresh?.();
    }
  }

  function requestUnprotect(targets: VM[]) {
    const protectedTargets = targets.filter((vm) => vm.protected);
    if (protectedTargets.length === 0) return;
    setUnprotectTargets(protectedTargets);
    setUnprotectOpen(true);
  }

  function handleBatchUnprotect() {
    const protectedVMs = selectedVMs.filter((vm) => vm.protected);
    if (protectedVMs.length === 0) {
      toast.error('No selected sandboxes are deletion protected.');
      return;
    }
    requestUnprotect(protectedVMs);
  }

  async function confirmUnprotect(ids: string[]) {
    const targets = ids
      .map((id) => vms.find((vm) => vm.id === id))
      .filter((vm): vm is VM => !!vm);
    const toastID = toast.loading(
      targets.length === 1
        ? 'Disabling protection…'
        : `Queueing protection removal for ${targets.length} sandboxes…`,
    );
    try {
      if (ids.length === 1) {
        await api.unprotectVM(ids[0]);
        toast.success(`Sandbox ${targets[0]?.name || ids[0]} protection disabled`, {
          id: toastID,
        });
      } else {
        const res = await api.bulkActionVMs({
          ids,
          action: 'unprotect',
          async: true,
        });
        if (res.status === 'queued') {
          toast.success(
            `Queued protection removal for ${res.queued ?? ids.length} sandboxes`,
            { id: toastID },
          );
        } else {
          toast.success(`Protection disabled for ${res.succeeded.length} sandboxes`, {
            id: toastID,
          });
        }
      }
      onRefresh?.();
    } catch (err) {
      toast.error(`Failed to update protection: ${errorMessage(err)}`, {
        id: toastID,
      });
      throw err;
    }
  }

  async function toggleProtection(targetVM: VM) {
    if (targetVM.protected) {
      requestUnprotect([targetVM]);
      return;
    }

    const toastID = toast.loading('Enabling protection…');
    try {
      await api.protectVM(targetVM.id);
      toast.success(`Sandbox ${targetVM.name} is now deletion protected`, {
        id: toastID,
      });
      onRefresh?.();
    } catch (err) {
      toast.error(`Failed to update protection: ${errorMessage(err)}`, {
        id: toastID,
      });
    }
  }

  async function executeBulkDelete(ids: string[]) {
    const protectedIds = ids.filter((id) => vms.find((v) => v.id === id)?.protected);
    if (protectedIds.length > 0) {
      toast.error(
        `Cannot delete ${protectedIds.length} protected sandbox(es). Unprotect them first.`,
      );
      ids = ids.filter((id) => !vms.find((v) => v.id === id)?.protected);
      if (ids.length === 0) {
        setSelectedIds([]);
        return;
      }
    }
    setSelectedIds([]);
    if (onBulkDelete) {
      await onBulkDelete(ids);
    } else {
      const toastID = toast.loading(`Queueing deletion of ${ids.length} sandbox(es)…`);
      try {
        const res = await api.bulkDeleteVMs(ids, { async: true });
        if (res.status === 'queued') {
          toast.success(`Queued deletion of ${res.queued ?? ids.length} sandbox(es)`, {
            id: toastID,
          });
          void resolveQueuedTask(res.task_id, toastID, { doneVerb: 'Deleted', noun: 'sandbox(es)' });
        } else {
          toast.success(`Deleted ${res.succeeded.length} sandbox(es)`, { id: toastID });
        }
        await onRefresh?.();
      } catch (err) {
        toast.error(`Delete failed: ${errorMessage(err)}`, { id: toastID });
        throw err;
      }
    }
  }

  // Volumes & Port Forwards filtered for selected sandbox
  const attachedVolumes = useMemo(() => {
    if (!selectedVM) return [];
    return volumes.filter(
      (vol) =>
        !vol.id.startsWith('vol_root_') &&
        (vol.attached_vm === selectedVM.name || vol.attached_vm === selectedVM.id),
    );
  }, [volumes, selectedVM]);

  const availableVolumes = useMemo(
    () =>
      volumes.filter(
        (vol) => !vol.id.startsWith('vol_root_') && vol.status === 'available',
      ),
    [volumes],
  );

  const vmPortForwards = useMemo(() => {
    if (!selectedVM) return [];
    return portForwards.filter(
      (pf) => pf.vm_id === selectedVM.id || pf.vm_name === selectedVM.name,
    );
  }, [portForwards, selectedVM]);

  return (
    <div className="space-y-4">
      {/* Top Page Title & Single [ ▷ New ] Button */}
      <div className="flex items-center justify-between">
        <h1 className="font-display text-[22px] font-medium tracking-tight text-foreground">
          Sandboxes
        </h1>

        <button
          type="button"
          onClick={onNew}
          className="inline-flex h-8 items-center gap-1.5 bg-primary px-3.5 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover transition-colors cursor-pointer"
        >
          <Play className="h-3 w-3" />
          <span>New</span>
        </button>
      </div>

      {/* Filter Bar */}
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative w-full sm:w-64">
          <input
            type="text"
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            placeholder="Search name, URL, hostname, id"
            className="h-8 w-full border border-border bg-background px-3 text-[12px] text-foreground placeholder:text-muted-foreground focus:border-primary focus:outline-none"
          />
        </div>

        <div className="relative">
          <select
            aria-label="Filter by state"
            value={stateFilter}
            onChange={(e) => setStateFilter(e.target.value)}
            className="h-8 appearance-none border border-border bg-background pl-2.5 pr-7 text-[12px] text-muted-foreground hover:text-foreground focus:border-primary focus:outline-none cursor-pointer"
          >
            <option value="all">State</option>
            <option value="running">Running</option>
            <option value="running_startup_script">Running Startup Script</option>
            <option value="running_build_script">Running Build Script</option>
            <option value="booting">Booting</option>
            <option value="paused">Paused (State Saved)</option>
            <option value="stopped">Stopped</option>
            <option value="queued">Queued</option>
            <option value="failed">Failed</option>
          </select>
          <ChevronDown className="pointer-events-none absolute right-2 top-1/2 h-3 w-3 -translate-y-1/2 text-muted-foreground" />
        </div>

        <div className="relative">
          <select
            aria-label="Filter by snapshot"
            value={snapshotFilter}
            onChange={(e) => setSnapshotFilter(e.target.value)}
            className="h-8 appearance-none border border-border bg-background pl-2.5 pr-7 text-[12px] text-muted-foreground hover:text-foreground focus:border-primary focus:outline-none cursor-pointer"
          >
            <option value="all">Snapshot</option>
            <option value="has-snapshot">Has snapshot</option>
            <option value="no-snapshot">No snapshot</option>
          </select>
          <ChevronDown className="pointer-events-none absolute right-2 top-1/2 h-3 w-3 -translate-y-1/2 text-muted-foreground" />
        </div>

        <div className="relative">
          <select
            aria-label="Filter by tier type"
            value={typeFilter}
            onChange={(e) => setTypeFilter(e.target.value)}
            className="h-8 appearance-none border border-border bg-background pl-2.5 pr-7 text-[12px] text-muted-foreground hover:text-foreground focus:border-primary focus:outline-none cursor-pointer"
          >
            <option value="all">Type</option>
            <option value="micro">micro (1 vCPU)</option>
            <option value="small">small (2 vCPU)</option>
            <option value="medium">medium (4 vCPU)</option>
            <option value="large">large (8+ vCPU)</option>
          </select>
          <ChevronDown className="pointer-events-none absolute right-2 top-1/2 h-3 w-3 -translate-y-1/2 text-muted-foreground" />
        </div>

        {selectedIds.length > 0 && (
          <div className="ml-auto flex flex-wrap items-center gap-1.5 border border-primary/60 bg-selected/60 px-2.5 py-1.5 shadow-sm">
            <span className="mr-1 inline-flex items-center gap-1.5 font-mono text-[11px] text-foreground">
              <span className="h-1.5 w-1.5 bg-primary" />
              {selectedIds.length} selected
            </span>
            <span className="h-4 w-px bg-border" />

            <button
              type="button"
              onClick={() => void handleBatchStart()}
              title="Start all selected stopped sandboxes"
              className="inline-flex h-6.5 items-center gap-1.5 border border-border bg-background px-2.5 text-[11px] font-medium text-foreground hover:border-success hover:text-success transition-colors cursor-pointer"
            >
              <Play className="h-3 w-3" />
              <span>Start</span>
            </button>
            <button
              type="button"
              onClick={requestBatchStop}
              title="Stop all selected running sandboxes"
              className="inline-flex h-6.5 items-center gap-1.5 border border-border bg-background px-2.5 text-[11px] font-medium text-foreground hover:border-warning hover:text-warning transition-colors cursor-pointer"
            >
              <Square className="h-3 w-3" />
              <span>Stop</span>
            </button>
            <button
              type="button"
              onClick={() => void handleBatchSnapshot()}
              title="Pause & save state for selected running sandboxes"
              className="inline-flex h-6.5 items-center gap-1.5 border border-border bg-background px-2.5 text-[11px] font-medium text-foreground hover:border-primary hover:text-primary dark:hover:text-[var(--accent-bright)] transition-colors cursor-pointer"
            >
              <Pause className="h-3 w-3" />
              <span>Pause</span>
            </button>
            <button
              type="button"
              onClick={() => void handleBatchClone()}
              title="Replicate all selected sandboxes"
              className="inline-flex h-6.5 items-center gap-1.5 border border-border bg-background px-2.5 text-[11px] font-medium text-foreground hover:border-primary hover:text-primary dark:hover:text-[var(--accent-bright)] transition-colors cursor-pointer"
            >
              <Copy className="h-3 w-3" />
              <span>Replicate</span>
            </button>
            {selectedVMs.some((vm) => vm.protected) && (
              <button
                type="button"
                onClick={handleBatchUnprotect}
                title="Remove deletion protection from selected sandboxes"
                className="inline-flex h-6.5 items-center gap-1.5 border border-border bg-background px-2.5 text-[11px] font-medium text-primary dark:text-[var(--accent-bright)] hover:border-primary transition-colors cursor-pointer"
              >
                <Shield className="h-3 w-3" />
                <span>Unprotect</span>
              </button>
            )}

            <span className="h-4 w-px bg-border" />
            <button
              type="button"
              onClick={() => setBulkDeleteOpen(true)}
              title="Delete all selected sandboxes"
              className="inline-flex h-6.5 items-center gap-1.5 border border-destructive/40 bg-destructive/10 px-2.5 text-[11px] font-medium text-destructive hover:bg-destructive/20 transition-colors cursor-pointer"
            >
              <Trash2 className="h-3 w-3" />
              <span>Delete</span>
            </button>
            <button
              type="button"
              onClick={() => setSelectedIds([])}
              title="Clear selection"
              aria-label="Clear selection"
              className="inline-flex h-6.5 w-6.5 items-center justify-center text-muted-foreground hover:text-foreground transition-colors cursor-pointer"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        )}
      </div>

      {/* Sandboxes Table */}
      <div className="border border-border bg-background">
        <div className="overflow-x-auto">
          <table className="w-full border-collapse text-left">
            <thead>
              <tr className="border-b border-border bg-muted/30 text-[11px] font-normal text-muted-foreground whitespace-nowrap">
                <th className="w-7 py-2 pl-2.5 pr-1">
                  <input
                    type="checkbox"
                    aria-label="Select all sandboxes"
                    checked={allSelected}
                    onChange={toggleAll}
                    className="h-3.5 w-3.5 accent-primary cursor-pointer"
                  />
                </th>
                <th className="py-2 px-1 font-normal">Name / URL</th>
                <th className="py-2 px-1 font-normal">Sandbox ID</th>
                <th className="py-2 px-1 font-normal">State</th>
                <th className="py-2 px-1 font-normal">Node / Pool</th>
                <th className="py-2 px-1 font-normal">Created</th>
                <th className="py-2 px-1 font-normal">Type</th>
                <th className="py-2 px-1 font-normal">
                  <span className="inline-flex items-center gap-0.5">
                    Auto-stop
                    <HelpCircle className="h-3 w-3 text-muted-foreground/70" />
                  </span>
                </th>
                <th className="py-2 px-1 font-normal">Snapshot</th>
                <th className="py-2 px-1 font-normal">
                  <span className="inline-flex items-center gap-0.5">
                    Resources
                    <HelpCircle className="h-3 w-3 text-muted-foreground/70" />
                  </span>
                </th>
                <th className="py-2 px-1 font-normal">
                  <span className="inline-flex items-center gap-0.5">
                    IP Address
                    <HelpCircle className="h-3 w-3 text-muted-foreground/70" />
                  </span>
                </th>
                <th className="py-2 px-1 font-normal">
                  <span className="inline-flex items-center gap-0.5">
                    URL / SSH
                    <HelpCircle className="h-3 w-3 text-muted-foreground/70" />
                  </span>
                </th>
                <th className="py-2 pl-1.5 pr-2.5 text-right font-normal">
                  Actions
                </th>
              </tr>
            </thead>

            {filteredVMs.length === 0 ? (
              <tbody>
                <tr>
                  <td colSpan={13} className="py-20 text-center">
                    <div className="mx-auto flex max-w-xs flex-col items-center justify-center space-y-3.5">
                      <svg
                        viewBox="0 0 120 110"
                        className="h-28 w-32 text-primary"
                        fill="currentColor"
                        shapeRendering="crispEdges"
                        aria-hidden="true"
                      >
                        <defs>
                          <pattern
                            id="compute-dots"
                            x="0"
                            y="0"
                            width="4"
                            height="4"
                            patternUnits="userSpaceOnUse"
                          >
                            <rect
                              x="0"
                              y="0"
                              width="2.2"
                              height="2.2"
                              fill="currentColor"
                              opacity="0.7"
                            />
                          </pattern>
                        </defs>
                        <polygon points="60,12 104,34 60,56 16,34" fill="url(#compute-dots)" />
                        <polygon points="16,38 58,59 58,98 16,77" fill="url(#compute-dots)" />
                        <polygon points="104,38 62,59 62,98 104,77" fill="url(#compute-dots)" />
                      </svg>

                      <p className="text-[12.5px] text-foreground/90">
                        {isLoading ? 'Connecting to compute daemon…' : 'No sandboxes yet.'}
                      </p>

                      <button
                        type="button"
                        onClick={onNew}
                        className="inline-flex h-8 items-center gap-1.5 bg-primary px-3.5 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover transition-colors"
                      >
                        <Play className="h-3 w-3" />
                        <span>New</span>
                      </button>
                    </div>
                  </td>
                </tr>
              </tbody>
            ) : (
              <tbody className="divide-y divide-border text-[11px] whitespace-nowrap">
                {filteredVMs.map((vm) => {
                  const isChecked = selectedIds.includes(vm.id);
                  const isSelected = selectedVM?.id === vm.id;
                  const access = sandboxAccess(vm);
                  const addressLabel = access.urlHost || access.ssh || access.sshHost || '—';
                  const addressHint = access.urlResolvable
                    ? access.urlNote
                    : access.sshNote || access.urlNote;
                  const primaryAddress = primarySandboxAddress(access);
                  const snapTag = vm.snapshot_path
                    ? vm.snapshot_path.split('/').pop() || 'snapshot'
                    : 'ubuntu-24';
                  const tierLabel = deriveTierLabel(vm.vcpus, vm.memory_mb);
                  const diskGb = Math.max(
                    1,
                    Math.round((vm.disk_mb || DEFAULT_DISK_MB) / 1024),
                  );
                  const resourcesStr = `${vm.vcpus} vCPU · ${formatMemory(vm.memory_mb)} · ${diskGb} GB`;
                  const shortId = (vm.internal_id || vm.id).slice(0, 12);
                  const nodeName =
                    (vm.worker_id && workerNameById[vm.worker_id]) ||
                    vm.worker_id ||
                    'local';
                  const poolLabel = vm.pool_id || 'default';

                  return (
                    <tr
                      key={vm.id}
                      onClick={() => selectSandbox(vm.id)}
                      className={cn(
                        'cursor-pointer transition-colors',
                        isSelected
                          ? 'bg-selected/75 shadow-[inset_3px_0_0_0_var(--primary)]'
                          : 'hover:bg-muted/40',
                      )}
                    >
                      <td
                        className="py-2 pl-2.5 pr-1"
                        onClick={(e) => e.stopPropagation()}
                      >
                        <input
                          type="checkbox"
                          aria-label={`Select ${vm.name}`}
                          checked={isChecked}
                          onChange={() => toggleRow(vm.id)}
                          className="h-3.5 w-3.5 accent-primary cursor-pointer"
                        />
                      </td>

                      <td className="py-2 px-1.5">
                        <div className="flex items-center gap-1.5 font-medium text-foreground">
                          <span>{vm.name}</span>
                          {(() => {
                            const rt = getRuntimeMeta(vm.runtime);
                            return (
                              <span
                                title={rt.title}
                                className={cn(
                                  'inline-flex items-center border px-1 py-0.5 text-[9px] font-mono uppercase leading-none',
                                  rt.className,
                                )}
                              >
                                {rt.label}
                              </span>
                            );
                          })()}
                          <span
                            title={
                              vm.network_id
                                ? `Shared network: ${networkNameById[vm.network_id] || vm.network_id}`
                                : 'Isolated network (default)'
                            }
                            className={cn(
                              'inline-flex items-center gap-0.5 border px-1 py-0.5 text-[9px] font-mono leading-none',
                              vm.network_id
                                ? 'border-primary/40 bg-primary/10 text-primary dark:text-[var(--accent-bright)]'
                                : 'border-border bg-muted/30 text-muted-foreground',
                            )}
                          >
                            <Network className="h-2.5 w-2.5" />
                            <span>
                              {vm.network_id
                                ? networkNameById[vm.network_id] || vm.network_id
                                : 'Isolated'}
                            </span>
                          </span>
                          {vm.protected && (
                            <span
                              title="Deletion protected"
                              className="inline-flex items-center gap-0.5 border border-primary/40 bg-primary/10 px-1 py-0.5 text-[9px] font-mono text-primary dark:text-[var(--accent-bright)] uppercase"
                            >
                              <Shield className="h-2.5 w-2.5" />
                              prot
                            </span>
                          )}
                        </div>
                        <div
                          className="flex items-center gap-1 font-mono text-[10px] text-muted-foreground"
                          title={addressHint}
                        >
                          <span className="max-w-[220px] truncate">{addressLabel}</span>
                          {primaryAddress ? (
                            <CopyButton
                              value={primaryAddress}
                              label={access.url ? 'Copy URL' : 'Copy SSH command'}
                              className="h-4 w-4"
                            />
                          ) : null}
                          {access.sshHost && !access.sshResolvable ? (
                            <span
                              className="text-warning"
                              aria-label="DNS delegation required"
                            >
                              DNS
                            </span>
                          ) : null}
                        </div>
                      </td>

                      <td
                        className="py-2 px-1.5 font-mono text-[10.5px]"
                        onClick={(e) => e.stopPropagation()}
                      >
                        <button
                          type="button"
                          onClick={() => copyText(vm.internal_id || vm.id)}
                          className="inline-flex items-center gap-1 border border-border bg-muted/40 px-1.5 py-0.5 text-foreground hover:border-primary transition-colors"
                          title={`Copy ${vm.internal_id || vm.id}`}
                        >
                          <span>{shortId}</span>
                          {copiedId === (vm.internal_id || vm.id) ? (
                            <Check className="h-2.5 w-2.5 text-success" />
                          ) : (
                            <Copy className="h-2.5 w-2.5 text-muted-foreground" />
                          )}
                        </button>
                      </td>

                      <td className="py-2 px-1.5">
                        <div className="flex items-center gap-1">
                          <span
                            className={cn(
                              'inline-flex items-center gap-1 border px-1.5 py-0.5 font-mono text-[9.5px] uppercase tracking-wider',
                              vm.status === 'running' &&
                                'border-success/40 bg-success/10 text-success',
                              vm.status === 'paused' &&
                                'border-warning/40 bg-warning/10 text-warning',
                              (vm.status === 'stopped' || vm.status === 'created') &&
                                'border-border bg-muted/40 text-muted-foreground',
                              vm.status === 'failed' &&
                                'border-destructive/40 bg-destructive/10 text-destructive',
                            )}
                          >
                            <span
                              className={cn(
                                'h-1.5 w-1.5',
                                vm.status === 'running' && 'bg-success',
                                vm.status === 'paused' && 'bg-warning',
                                (vm.status === 'stopped' || vm.status === 'created') &&
                                  'bg-muted-foreground',
                                vm.status === 'failed' && 'bg-destructive',
                              )}
                            />
                            {vm.status === 'paused' ? 'PAUSED (STATE SAVED)' : vm.status}
                          </span>
                          {vm.auto_hibernated && (
                            <span
                              title={vm.hibernate_reason || 'Auto-hibernated to SSD'}
                              className="inline-flex items-center border border-warning/40 bg-warning/10 px-1 py-0.5 font-mono text-[9px] uppercase text-warning"
                            >
                              SSD Hibernated
                            </span>
                          )}
                        </div>
                      </td>

                      <td className="py-2 px-1.5 font-mono text-[10.5px]">
                        <div className="text-foreground truncate max-w-[140px]" title={vm.worker_id || ''}>
                          {nodeName}
                        </div>
                        <div className="text-[9.5px] text-muted-foreground">
                          pool:{poolLabel}
                        </div>
                      </td>

                      <td className="py-2 px-1.5 font-mono text-[10.5px] text-muted-foreground tabular">
                        {formatRelativeTime(vm.created_at)}
                      </td>

                      <td className="py-2 px-1.5 font-mono text-[10.5px] text-foreground tabular">
                        {tierLabel}
                      </td>

                      <td className="py-2 px-1.5 font-mono text-[10.5px] text-muted-foreground tabular">
                        {vm.status === 'running'
                          ? 'Manual'
                          : vm.status === 'paused'
                            ? 'Paused'
                            : '—'}
                      </td>

                      <td className="py-2 px-1.5 font-mono text-[10.5px]">
                        <span className="border border-border bg-muted/30 px-1 py-0.5 text-muted-foreground">
                          {snapTag}
                        </span>
                      </td>

                      <td className="py-2 px-1.5 font-mono text-[10.5px] text-foreground tabular">
                        {resourcesStr}
                      </td>

                      <td className="py-2 px-1.5 font-mono text-[10.5px] text-muted-foreground tabular">
                        {vm.ip_address || '—'}
                      </td>

                      <td
                        className="py-2 px-1.5"
                        onClick={(e) => e.stopPropagation()}
                      >
                        <div className="flex items-center gap-1" title={addressHint}>
                          {access.url ? (
                            <a
                              href={access.url}
                              target="_blank"
                              rel="noopener noreferrer"
                              className="max-w-[220px] truncate font-mono text-[10.5px] text-[color:var(--link)] hover:underline"
                            >
                              {access.url}
                            </a>
                          ) : (
                            <span className="max-w-[220px] truncate font-mono text-[10.5px] text-muted-foreground">
                              {access.ssh || '—'}
                            </span>
                          )}
                          {primaryAddress ? (
                            <CopyButton
                              value={primaryAddress}
                              label={access.url ? 'Copy URL' : 'Copy SSH command'}
                              className="h-5 w-5 shrink-0"
                            />
                          ) : null}
                        </div>
                      </td>

                      <td
                        className="py-2 pl-1.5 pr-2.5 text-right"
                        onClick={(e) => e.stopPropagation()}
                      >
                        <div className="inline-flex items-center gap-1">
                          {vm.status.startsWith('running') ? (
                            <>
                              <button
                                type="button"
                                onClick={() => setStopConfirmTargets([vm])}
                                title="Stop Sandbox"
                                className="flex h-6 items-center gap-1 border border-border bg-background px-1.5 text-[10px] text-muted-foreground hover:border-warning hover:text-warning transition-colors"
                              >
                                <Square className="h-2.5 w-2.5" />
                                <span>Stop</span>
                              </button>
                              {vm.status === 'running' && (
                                <button
                                  type="button"
                                  onClick={() => onSnapshot(vm)}
                                  title="Pause Sandbox (Save State)"
                                  aria-label={`Pause ${vm.name}`}
                                  className="flex h-6 items-center gap-1 border border-border bg-background px-1.5 text-[10px] text-muted-foreground hover:border-warning hover:text-warning transition-colors"
                                >
                                  <Pause className="h-2.5 w-2.5" />
                                  <span>Pause</span>
                                </button>
                              )}
                            </>
                          ) : vm.status === 'paused' ? (
                            <button
                              type="button"
                              onClick={() => onResume(vm)}
                              title="Resume from Snapshot"
                              aria-label={`Resume ${vm.name}`}
                              className="flex h-6 items-center gap-1 border border-border bg-background px-1.5 text-[10px] text-success hover:border-success transition-colors"
                            >
                              <RotateCcw className="h-2.5 w-2.5" />
                              <span>Resume</span>
                            </button>
                          ) : (
                            <button
                              type="button"
                              onClick={() => onRun(vm)}
                              title="Start Sandbox"
                              className="flex h-6 items-center gap-1 border border-border bg-background px-1.5 text-[10px] text-success hover:border-success transition-colors"
                            >
                              <Play className="h-2.5 w-2.5" />
                              <span>Start</span>
                            </button>
                          )}

                          <button
                            type="button"
                            onClick={() => setSnapshotTarget(vm)}
                            title="Create Snapshot"
                            aria-label={`Snapshot ${vm.name}`}
                            className="flex h-6 items-center gap-1 border border-border bg-background px-1.5 text-[10px] text-muted-foreground hover:border-primary hover:text-foreground transition-colors"
                          >
                            <Camera className="h-2.5 w-2.5" />
                            <span>Snapshot</span>
                          </button>

                          <button
                            type="button"
                            onClick={() => setCloneTarget(vm)}
                            title="Replicate Sandbox"
                            aria-label={`Replicate ${vm.name}`}
                            className="flex h-6 items-center gap-1 border border-border bg-background px-1.5 text-[10px] text-muted-foreground hover:border-primary hover:text-foreground transition-colors"
                          >
                            <Copy className="h-2.5 w-2.5" />
                            <span>Replicate</span>
                          </button>

                          <DropdownMenu>
                            <DropdownMenuTrigger asChild>
                              <button
                                type="button"
                                title="More actions"
                                aria-label={`More actions for ${vm.name}`}
                                className="flex h-6 w-6 items-center justify-center border border-border bg-background text-muted-foreground hover:border-primary hover:text-foreground transition-colors outline-none data-[state=open]:border-primary data-[state=open]:text-foreground"
                              >
                                <MoreHorizontal className="h-3 w-3" />
                              </button>
                            </DropdownMenuTrigger>
                            <DropdownMenuContent align="end" className="w-52">
                              <DropdownMenuItem onSelect={() => setOptionsTarget(vm)}>
                                <SlidersHorizontal className="h-3.5 w-3.5 text-primary" />
                                Options &amp; Settings
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem
                                onSelect={() =>
                                  openSSHTerminalWindow(vm.id, vm.name, 'compute')
                                }
                              >
                                <Terminal className="h-3.5 w-3.5" />
                                Pop Out Terminal
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                onSelect={() => openConsoleWindow(vm.id)}
                                disabled={!vm.status.startsWith('running')}
                              >
                                <ExternalLink className="h-3.5 w-3.5" />
                                Console
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                onSelect={() => access.ssh && copyText(access.ssh)}
                                disabled={!access.ssh}
                              >
                                <Copy className="h-3.5 w-3.5" />
                                Copy SSH command
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                onSelect={() => access.url && copyText(access.url)}
                                disabled={!access.url}
                              >
                                <Copy className="h-3.5 w-3.5" />
                                Copy URL
                              </DropdownMenuItem>
                              <DropdownMenuItem onSelect={() => setSnapshotTarget(vm)}>
                                <Camera className="h-3.5 w-3.5" />
                                Snapshot
                              </DropdownMenuItem>
                              <DropdownMenuItem onSelect={() => setCloneTarget(vm)}>
                                <Copy className="h-3.5 w-3.5" />
                                Clone
                              </DropdownMenuItem>
                              <DropdownMenuItem onSelect={() => openResizeModal(vm)}>
                                <Scaling className="h-3.5 w-3.5" />
                                Resize
                              </DropdownMenuItem>
                              {isAdmin && (
                                <DropdownMenuItem onSelect={() => openMigrateModal(vm)}>
                                  <ArrowRightLeft className="h-3.5 w-3.5" />
                                  Migrate Sandbox
                                </DropdownMenuItem>
                              )}
                              <DropdownMenuItem onSelect={() => onInspect(vm)}>
                                <Server className="h-3.5 w-3.5" />
                                JSON Spec
                              </DropdownMenuItem>
                              <DropdownMenuItem
                                onSelect={() => void toggleProtection(vm)}
                              >
                                <Shield className="h-3.5 w-3.5" />
                                {vm.protected ? 'Unprotect' : 'Protect'}
                              </DropdownMenuItem>
                              <DropdownMenuSeparator />
                              <DropdownMenuItem
                                variant="destructive"
                                onSelect={() => onDelete(vm)}
                                disabled={vm.protected}
                              >
                                <Trash2 className="h-3.5 w-3.5" />
                                {vm.protected ? 'Delete (protected)' : 'Delete'}
                              </DropdownMenuItem>
                            </DropdownMenuContent>
                          </DropdownMenu>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            )}
          </table>
        </div>
      </div>

      {/* Docked Sandbox Terminal Drawer — stays visible in the viewport regardless of table length */}
      {selectedVM && (
        <>
          {panelMode === 'expanded' && (
            <div
              className="fixed inset-0 z-40 bg-black/55 backdrop-blur-[1px]"
              onClick={() => setPanelMode('docked')}
              aria-hidden="true"
            />
          )}
          <div
            data-testid="sandbox-detail-panel"
            data-panel-mode={panelMode}
            className={cn(
              'flex flex-col border border-border border-t-2 border-t-primary bg-background',
              panelMode === 'expanded'
                ? 'fixed inset-4 sm:inset-6 z-50 shadow-2xl'
                : 'sticky bottom-0 z-30 shadow-[0_-12px_36px_-8px_rgba(0,0,0,0.45)] dark:shadow-[0_-16px_44px_-8px_rgba(0,0,0,0.75)]',
              isResizingDrawer && 'select-none',
            )}
          >
            {/* Drag-to-resize handle (docked mode only) */}
            {panelMode === 'docked' && (
              <div
                role="separator"
                aria-orientation="horizontal"
                aria-label="Resize sandbox panel"
                title="Drag to resize panel (double-click to reset)"
                onPointerDown={handleDrawerResizeStart}
                onDoubleClick={() => setDrawerHeight(360)}
                className="group flex h-2 w-full cursor-ns-resize items-center justify-center bg-muted/20 hover:bg-primary/15 transition-colors"
              >
                <span className="h-0.5 w-10 rounded-full bg-border group-hover:bg-primary transition-colors" />
              </div>
            )}

            {/* Open Sandbox Session Tabs (shown when multiple sandboxes have been opened) */}
            {openTerminalTabs.length > 1 && (
              <div
                role="tablist"
                aria-label="Open sandbox sessions"
                className="flex items-center gap-1 overflow-x-auto border-b border-border bg-muted/30 px-2 pt-1"
              >
                {openTerminalTabs.map((tabVM) => {
                  const isActiveTab = tabVM.id === selectedVM.id;
                  return (
                    <div
                      key={tabVM.id}
                      role="tab"
                      aria-selected={isActiveTab}
                      onClick={() => selectSandbox(tabVM.id)}
                      className={cn(
                        'group flex max-w-[200px] shrink-0 cursor-pointer items-center gap-1.5 border px-2.5 py-1 font-mono text-[11px] transition-colors',
                        isActiveTab
                          ? '-mb-px border-border border-b-background bg-background text-foreground font-medium'
                          : 'border-transparent text-muted-foreground hover:bg-muted/50 hover:text-foreground',
                      )}
                    >
                      <span
                        className={cn(
                          'h-1.5 w-1.5 shrink-0',
                          tabVM.status === 'running' && 'bg-success',
                          tabVM.status === 'paused' && 'bg-warning',
                          (tabVM.status === 'stopped' || tabVM.status === 'created') &&
                            'bg-muted-foreground',
                          tabVM.status === 'failed' && 'bg-destructive',
                        )}
                      />
                      <span className="truncate">{tabVM.name}</span>
                      <button
                        type="button"
                        onClick={(e) => {
                          e.stopPropagation();
                          closeTerminalTab(tabVM.id);
                        }}
                        aria-label={`Close ${tabVM.name} tab`}
                        title={`Close ${tabVM.name} session`}
                        className="ml-0.5 flex h-4 w-4 shrink-0 items-center justify-center text-muted-foreground opacity-60 hover:bg-muted hover:text-foreground hover:opacity-100 transition-opacity"
                      >
                        <X className="h-2.5 w-2.5" />
                      </button>
                    </div>
                  );
                })}
              </div>
            )}

            {/* Streamlined Terminal Top Bar */}
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border bg-muted/20 px-3 py-1.5">
            <div className="flex flex-wrap items-center gap-1.5 min-w-0">
              <span className="flex h-6 w-6 shrink-0 items-center justify-center border border-border bg-background text-primary">
                <Terminal className="h-3.5 w-3.5" />
              </span>
              <span className="font-display text-[14px] font-semibold text-foreground truncate">
                {selectedVM.name}
              </span>
              {(() => {
                const rt = getRuntimeMeta(selectedVM.runtime);
                return (
                  <span
                    title={rt.title}
                    className={cn(
                      'inline-flex items-center border px-1.5 py-0.5 font-mono text-[9.5px] uppercase tracking-wider leading-none',
                      rt.className,
                    )}
                  >
                    {rt.label}
                  </span>
                );
              })()}
              <span
                title={
                  selectedVM.network_id
                    ? `Shared network: ${networkNameById[selectedVM.network_id] || selectedVM.network_id}`
                    : 'Isolated network (default)'
                }
                className={cn(
                  'inline-flex items-center gap-1 border px-1.5 py-0.5 font-mono text-[9.5px] leading-none',
                  selectedVM.network_id
                    ? 'border-primary/40 bg-primary/10 text-primary dark:text-[var(--accent-bright)]'
                    : 'border-border bg-muted/30 text-muted-foreground',
                )}
              >
                <Network className="h-2.5 w-2.5" />
                <span>
                  {selectedVM.network_id
                    ? networkNameById[selectedVM.network_id] || selectedVM.network_id
                    : 'Isolated'}
                </span>
              </span>
              <span
                className={cn(
                  'inline-flex items-center gap-1 border px-1.5 py-0.5 font-mono text-[9.5px] uppercase tracking-wider',
                  selectedVM.status === 'running' &&
                    'border-success/40 bg-success/10 text-success',
                  selectedVM.status === 'paused' &&
                    'border-warning/40 bg-warning/10 text-warning',
                  (selectedVM.status === 'stopped' ||
                    selectedVM.status === 'created') &&
                    'border-border bg-muted/40 text-muted-foreground',
                  selectedVM.status === 'failed' &&
                    'border-destructive/40 bg-destructive/10 text-destructive',
                )}
              >
                {selectedVM.status === 'paused'
                  ? 'PAUSED (STATE SAVED)'
                  : selectedVM.status}
              </span>
              {selectedVM.auto_hibernated && (
                <span
                  title={selectedVM.hibernate_reason || 'Auto-hibernated to SSD'}
                  className="inline-flex items-center border border-warning/40 bg-warning/10 px-1.5 py-0.5 font-mono text-[9.5px] uppercase text-warning"
                >
                  SSD Hibernated
                </span>
              )}
              {selectedVM.protected && (
                <span className="inline-flex items-center gap-1 border border-primary/40 bg-primary/10 px-1.5 py-0.5 font-mono text-[9.5px] uppercase text-primary dark:text-[var(--accent-bright)]">
                  <Shield className="h-2.5 w-2.5" />
                  Protected
                </span>
              )}

              {/* Terminal User Toggle (only when running non-container sandboxes) */}
              {selectedVM.status === 'running' && selectedVM.runtime !== 'podman' && (
                <div className="ml-2 flex items-center gap-1.5 border-l border-border pl-2.5">
                  <span className="font-mono text-[10.5px] text-muted-foreground">
                    User:
                  </span>
                  <div className="inline-flex border border-border bg-background">
                    {(['compute', 'root'] as const).map((u) => (
                      <button
                        key={u}
                        type="button"
                        onClick={() => setTerminalUser(u)}
                        className={cn(
                          'px-2 py-0.5 font-mono text-[10.5px] transition-colors',
                          terminalUser === u
                            ? 'bg-primary text-primary-foreground font-medium'
                            : 'text-muted-foreground hover:text-foreground',
                        )}
                      >
                        {u}
                      </button>
                    ))}
                  </div>
                </div>
              )}
            </div>

            {/* Actions Toolbar */}
            <div className="ml-auto flex flex-wrap items-center gap-1">
              {selectedVM.status === 'running' && (
                <>
                  <button
                    type="button"
                    onClick={() => terminalRef.current?.reconnect()}
                    className="inline-flex h-7 items-center gap-1 border border-border bg-background px-2 font-mono text-[11px] text-foreground hover:border-primary transition-colors"
                    title="Reconnect SSH terminal session"
                  >
                    <RotateCcw className="h-3 w-3" />
                    <span>Reconnect</span>
                  </button>
                  <button
                    type="button"
                    onClick={() => openConsoleWindow(selectedVM.id)}
                    className="inline-flex h-7 items-center gap-1 border border-border bg-background px-2 font-mono text-[11px] text-foreground hover:border-primary transition-colors"
                    title="Open raw runtime console (QEMU/Podman/Firecracker)"
                  >
                    <Terminal className="h-3 w-3" />
                    <span>Console</span>
                  </button>
                  <button
                    type="button"
                    onClick={() =>
                      openSSHTerminalWindow(
                        selectedVM.id,
                        selectedVM.name,
                        terminalUser,
                      )
                    }
                    className="inline-flex h-7 items-center gap-1 border border-border bg-background px-2 font-mono text-[11px] text-foreground hover:border-primary transition-colors"
                    title="Open terminal in a separate window"
                  >
                    <ExternalLink className="h-3 w-3" />
                    <span>Pop Out</span>
                  </button>
                </>
              )}

              {/* Stop Button directly accessible when running or executing scripts */}
              {selectedVM.status.startsWith('running') && (
                <button
                  type="button"
                  onClick={() => setStopConfirmTargets([selectedVM])}
                  className="inline-flex h-7 items-center gap-1 border border-warning/40 bg-warning/10 px-2 font-mono text-[11px] font-medium text-warning hover:bg-warning hover:text-[#1c1400] transition-colors"
                  title="Stop sandbox"
                >
                  <Square className="h-3 w-3" />
                  <span>Stop</span>
                </button>
              )}

              {/* Dedicated All-in-One Options & Settings Popup Trigger */}
              <button
                type="button"
                onClick={() => setOptionsTarget(selectedVM)}
                className="inline-flex h-7 items-center gap-1 border border-primary/50 bg-primary/10 px-2 font-mono text-[11px] font-medium text-primary hover:bg-primary hover:text-primary-foreground transition-colors"
                title="View all sandbox options, compute specs, volumes, network & settings in one place"
              >
                <SlidersHorizontal className="h-3 w-3" />
                <span>Options &amp; Settings</span>
              </button>

              {/* More Dropdown Menu */}
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <button
                    type="button"
                    className="inline-flex h-7 items-center gap-1 border border-border bg-background px-2 text-[11px] text-foreground hover:border-primary transition-colors"
                  >
                    <span>More</span>
                    <ChevronDown className="h-3 w-3 text-muted-foreground" />
                  </button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="w-52">
                  <DropdownMenuItem onSelect={() => setOptionsTarget(selectedVM)}>
                    <SlidersHorizontal className="h-3.5 w-3.5 text-primary" />
                    All Options &amp; Settings
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    onSelect={() => openConsoleWindow(selectedVM.id)}
                    disabled={!selectedVM.status.startsWith('running')}
                  >
                    <Terminal className="h-3.5 w-3.5" />
                    Console
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  {selectedVM.status.startsWith('running') ? (
                    <>
                      <DropdownMenuItem onSelect={() => void handleRestartVM(selectedVM)}>
                        <RotateCcw className="h-3.5 w-3.5" />
                        Restart Sandbox
                      </DropdownMenuItem>
                      <DropdownMenuItem onSelect={() => setStopConfirmTargets([selectedVM])}>
                        <Square className="h-3.5 w-3.5 text-warning" />
                        Stop Sandbox
                      </DropdownMenuItem>
                      {selectedVM.status === 'running' && (
                        <DropdownMenuItem onSelect={() => onSnapshot(selectedVM)}>
                          <Pause className="h-3.5 w-3.5" />
                          Pause &amp; Save State
                        </DropdownMenuItem>
                      )}
                    </>
                  ) : selectedVM.status === 'paused' ? (
                    <>
                      <DropdownMenuItem onSelect={() => onResume(selectedVM)}>
                        <RotateCcw className="h-3.5 w-3.5 text-success" />
                        Resume Sandbox
                      </DropdownMenuItem>
                      <DropdownMenuItem onSelect={() => setStopConfirmTargets([selectedVM])}>
                        <Square className="h-3.5 w-3.5 text-warning" />
                        Stop Sandbox
                      </DropdownMenuItem>
                    </>
                  ) : (
                    <DropdownMenuItem onSelect={() => onRun(selectedVM)}>
                      <Play className="h-3.5 w-3.5 text-success" />
                      Start Sandbox
                    </DropdownMenuItem>
                  )}
                  <DropdownMenuSeparator />
                  <DropdownMenuItem onSelect={() => setSnapshotTarget(selectedVM)}>
                    <Camera className="h-3.5 w-3.5" />
                    Snapshot
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => setCloneTarget(selectedVM)}>
                    <Copy className="h-3.5 w-3.5" />
                    Clone
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => openResizeModal(selectedVM)}>
                    <Scaling className="h-3.5 w-3.5" />
                    Resize
                  </DropdownMenuItem>
                  {isAdmin && (
                    <DropdownMenuItem onSelect={() => openMigrateModal(selectedVM)}>
                      <ArrowRightLeft className="h-3.5 w-3.5" />
                      Migrate Sandbox
                    </DropdownMenuItem>
                  )}
                  <DropdownMenuItem onSelect={() => void toggleProtection(selectedVM)}>
                    <Shield className="h-3.5 w-3.5" />
                    {selectedVM.protected ? 'Unprotect' : 'Protect'}
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => onInspect(selectedVM)}>
                    <Server className="h-3.5 w-3.5" />
                    JSON Spec
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem
                    variant="destructive"
                    disabled={selectedVM.protected}
                    onSelect={() => onDelete(selectedVM)}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                    {selectedVM.protected ? 'Delete (protected)' : 'Delete'}
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>

              {/* Minimize / Restore Docked Drawer */}
              <button
                type="button"
                onClick={() =>
                  setPanelMode((prev) =>
                    prev === 'minimized' ? 'docked' : 'minimized',
                  )
                }
                className="flex h-7 w-7 items-center justify-center border border-border text-muted-foreground hover:text-foreground hover:border-border/80 transition-colors"
                title={panelMode === 'minimized' ? 'Restore panel' : 'Minimize panel'}
                aria-label={panelMode === 'minimized' ? 'Restore panel' : 'Minimize panel'}
              >
                {panelMode === 'minimized' ? (
                  <ChevronUp className="h-3.5 w-3.5" />
                ) : (
                  <ChevronDown className="h-3.5 w-3.5" />
                )}
              </button>

              {/* Expand / Restore Full-Screen Panel */}
              <button
                type="button"
                onClick={() =>
                  setPanelMode((prev) =>
                    prev === 'expanded' ? 'docked' : 'expanded',
                  )
                }
                className="flex h-7 w-7 items-center justify-center border border-border text-muted-foreground hover:text-foreground hover:border-border/80 transition-colors"
                title={panelMode === 'expanded' ? 'Restore docked panel' : 'Maximize panel'}
                aria-label={panelMode === 'expanded' ? 'Restore docked panel' : 'Maximize panel'}
              >
                {panelMode === 'expanded' ? (
                  <Minimize2 className="h-3.5 w-3.5" />
                ) : (
                  <Maximize2 className="h-3.5 w-3.5" />
                )}
              </button>

              {/* Close Detail Panel */}
              <button
                type="button"
                onClick={closeDetailPanel}
                className="flex h-7 w-7 items-center justify-center border border-border text-muted-foreground hover:text-foreground hover:border-border/80 transition-colors"
                title="Close terminal panel"
                aria-label="Close detail panel"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            </div>
          </div>

          {/* Pure Interactive SSH Terminal - No Bloat Below */}
          <div
            className={cn(
              panelMode === 'minimized' && 'hidden',
              panelMode === 'expanded' && 'flex-1 min-h-0 flex flex-col',
            )}
          >
            {selectedVM.status === 'running' ||
            selectedVM.status === 'running_startup_script' ||
            selectedVM.status === 'running_build_script' ||
            selectedVM.status === 'running_build_command' ? (
              <div
                style={
                  panelMode === 'docked'
                    ? { height: `${drawerHeight}px` }
                    : undefined
                }
                className={cn(
                  'flex flex-col w-full bg-[#0a0a0a]',
                  panelMode === 'expanded' && 'flex-1 min-h-0',
                )}
              >
                {(selectedVM.status === 'running_startup_script' ||
                  selectedVM.status === 'running_build_script' ||
                  selectedVM.status === 'running_build_command') && (
                  <div className="flex flex-wrap items-center justify-between gap-2 px-3 py-1.5 bg-cyan-950/40 border-b border-cyan-800/30 text-[11px] text-cyan-300 shrink-0">
                    <span className="flex items-center gap-1.5 font-medium">
                      <span className="h-2 w-2 rounded-full bg-cyan-400 animate-pulse" />
                      {selectedVM.status === 'running_startup_script'
                        ? 'Executing Startup Script'
                        : 'Executing Build Script'}{' '}
                      — Live Feedback Session
                    </span>
                    <div className="flex items-center gap-2">
                      <span className="text-[10.5px] text-muted-foreground hidden sm:inline">
                        Interactive SSH session will open automatically when finished
                      </span>
                      <button
                        type="button"
                        onClick={() => setStopConfirmTargets([selectedVM])}
                        className="inline-flex items-center gap-1 border border-warning/50 bg-warning/10 px-2 py-0.5 text-[10.5px] font-mono text-warning hover:bg-warning hover:text-[#1c1400] transition-colors"
                        title="Stop this sandbox now if stuck"
                      >
                        <Square className="h-2.5 w-2.5" />
                        <span>Stop Sandbox</span>
                      </button>
                      <button
                        type="button"
                        disabled={selectedVM.protected}
                        onClick={() => onDelete(selectedVM)}
                        className="inline-flex items-center gap-1 border border-destructive/50 bg-destructive/10 px-2 py-0.5 text-[10.5px] font-mono text-destructive hover:bg-destructive hover:text-destructive-foreground transition-colors disabled:opacity-50"
                        title={selectedVM.protected ? 'Sandbox is protected' : 'Delete this sandbox now'}
                      >
                        <Trash2 className="h-2.5 w-2.5" />
                        <span>Delete Sandbox</span>
                      </button>
                    </div>
                  </div>
                )}
                <div className="relative flex-1 w-full overflow-hidden">
                  {persistedTerminalVMIds.map((id) => (
                    <div
                      key={id}
                      className={cn(
                        'h-full w-full',
                        id === selectedVM.id ? 'block' : 'hidden',
                      )}
                    >
                      <SSHTerminal
                        ref={id === selectedVM.id ? terminalRef : undefined}
                        vmId={id}
                        user={terminalUser}
                        raw
                        autoFocus={id === selectedVM.id}
                        className="h-full w-full"
                      />
                    </div>
                  ))}
                </div>
              </div>
            ) : (
              <div className="flex flex-col items-center justify-center gap-3 bg-muted/10 px-4 py-14 text-center">
                <Terminal className="h-7 w-7 text-muted-foreground" />
                <div className="space-y-1">
                  <p className="text-[13.5px] font-medium text-foreground">
                    Sandbox is {selectedVM.status}
                  </p>
                  <p className="text-[11.5px] text-muted-foreground">
                    {selectedVM.status === 'paused'
                      ? 'Resume the saved state to open an interactive shell.'
                      : 'Start the sandbox to open an interactive SSH terminal.'}
                  </p>
                </div>
                {selectedVM.status === 'paused' ? (
                  <button
                    type="button"
                    onClick={() => onResume(selectedVM)}
                    className="inline-flex h-8 items-center gap-1.5 bg-primary px-3.5 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover transition-colors"
                  >
                    <RotateCcw className="h-3.5 w-3.5" />
                    <span>Resume Sandbox</span>
                  </button>
                ) : (
                  <button
                    type="button"
                    onClick={() => onRun(selectedVM)}
                    className="inline-flex h-8 items-center gap-1.5 bg-primary px-3.5 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover transition-colors"
                  >
                    <Play className="h-3.5 w-3.5" />
                    <span>Start Sandbox</span>
                  </button>
                )}
              </div>
            )}
          </div>
        </div>
        </>
      )}

      {/* Stop confirmation dialog */}
      <AlertDialog
        open={stopConfirmTargets !== null}
        onOpenChange={(open) => !open && setStopConfirmTargets(null)}
      >
        <AlertDialogContent className="max-w-md w-[calc(100%-2rem)]">
          <AlertDialogHeader>
            <div className="mb-1 flex h-10 w-10 items-center justify-center rounded-lg border border-warning/40 bg-warning/10 text-warning">
              <Square className="h-4 w-4 fill-current" />
            </div>
            <AlertDialogTitle>
              {stopConfirmTargets && stopConfirmTargets.length > 1
                ? `Stop ${stopConfirmTargets.length} running sandboxes?`
                : `Stop ${stopConfirmTargets?.[0]?.name ?? 'sandbox'}?`}
            </AlertDialogTitle>
            <AlertDialogDescription>
              Running microVM processes will be shut down and their resources
              released. Unsaved work inside the guest will be lost.
            </AlertDialogDescription>
          </AlertDialogHeader>

          {stopConfirmTargets && stopConfirmTargets.length > 1 && (
            <div className="my-2 max-h-40 space-y-1 overflow-y-auto border border-border bg-secondary/30 p-2.5 text-xs">
              {stopConfirmTargets.map((vm) => (
                <div
                  key={vm.id}
                  className="flex items-center justify-between gap-2 border-b border-border/40 py-1 last:border-b-0"
                >
                  <span className="truncate font-medium text-foreground">
                    {vm.name}
                  </span>
                  <span className="shrink-0 font-mono text-[10px] text-muted-foreground">
                    {vm.ip_address || vm.id.slice(0, 8)}
                  </span>
                </div>
              ))}
            </div>
          )}

          <AlertDialogFooter className="mt-3 flex flex-row justify-end gap-2">
            <AlertDialogCancel className="border-border bg-background hover:bg-muted text-foreground px-4">
              Cancel
            </AlertDialogCancel>
            <AlertDialogAction
              onClick={(e) => {
                e.preventDefault();
                confirmStop();
              }}
              className="bg-warning text-[#1c1400] hover:bg-warning/90 font-medium px-4 inline-flex items-center"
            >
              <Square className="mr-1.5 h-3.5 w-3.5 fill-current" />
              {stopConfirmTargets && stopConfirmTargets.length > 1
                ? `Stop ${stopConfirmTargets.length} sandboxes`
                : 'Stop sandbox'}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Resize Sandbox Modal (provisions resized clone) */}
      {resizeTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4"
          onClick={() => setResizeTarget(null)}
        >
          <form
            role="dialog"
            aria-modal="true"
            onClick={(e) => e.stopPropagation()}
            onSubmit={(e) => void handleResizeSubmit(e)}
            className="w-full max-w-md border border-border bg-background p-5 space-y-4 text-foreground"
          >
            <div className="flex items-center justify-between">
              <div className="flex items-center gap-2">
                <Scaling className="h-4 w-4 text-primary" />
                <h2 className="text-[15px] font-medium">
                  Resize {resizeTarget.name}
                </h2>
              </div>
              <button
                type="button"
                onClick={() => setResizeTarget(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <p className="text-[11.5px] text-muted-foreground">
              Provisions a resized sandbox from {resizeTarget.name}&apos;s disk state
              with updated vCPU, memory, or disk capacity.
            </p>
            <div className="space-y-3">
              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  New Sandbox Name
                </label>
                <input
                  type="text"
                  value={resizeName}
                  onChange={(e) => setResizeName(e.target.value)}
                  required
                  className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px]"
                />
              </div>
              <div className="grid grid-cols-3 gap-2">
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    vCPUs
                  </label>
                  <select
                    value={resizeVcpus}
                    onChange={(e) => setResizeVcpus(Number(e.target.value))}
                    className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px]"
                  >
                    {[1, 2, 4, 8, 16].map((c) => (
                      <option key={c} value={c}>
                        {c} vCPU
                      </option>
                    ))}
                  </select>
                </div>
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Memory
                  </label>
                  <select
                    value={resizeMemoryMb}
                    onChange={(e) => setResizeMemoryMb(Number(e.target.value))}
                    className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px]"
                  >
                    {[512, 1024, 2048, 4096, 8192, 16384, 32768].map((m) => (
                      <option key={m} value={m}>
                        {formatMemory(m)}
                      </option>
                    ))}
                  </select>
                </div>
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Disk (GB)
                  </label>
                  <input
                    type="number"
                    min={10}
                    max={500}
                    value={resizeDiskGb}
                    onChange={(e) => setResizeDiskGb(Number(e.target.value) || 20)}
                    className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px]"
                  />
                </div>
              </div>
              <label className="flex items-center gap-2 text-[12px] text-muted-foreground cursor-pointer">
                <input
                  type="checkbox"
                  checked={resizeAutoStart}
                  onChange={(e) => setResizeAutoStart(e.target.checked)}
                  className="h-3.5 w-3.5 accent-primary"
                />
                <span>Start resized sandbox immediately</span>
              </label>
            </div>
            <div className="flex justify-end gap-2 pt-2 border-t border-border">
              <button
                type="button"
                onClick={() => setResizeTarget(null)}
                className="h-8 border border-border px-3 text-[12px] text-muted-foreground hover:text-foreground"
              >
                Cancel
              </button>
              <button
                type="submit"
                className="h-8 bg-primary px-3.5 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover"
              >
                Provision Resized
              </button>
            </div>
          </form>
        </div>
      )}

      {/* Migrate Sandbox Modal */}
      {migrateTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4"
          onClick={() => setMigrateTarget(null)}
        >
          <form
            role="dialog"
            aria-modal="true"
            aria-label="Migrate Sandbox"
            onClick={(e) => e.stopPropagation()}
            onSubmit={handleMigrateSubmit}
            className="w-full max-w-md border border-border bg-background p-5 space-y-4 text-foreground"
          >
            <div className="flex items-center justify-between">
              <div className="flex items-center gap-2">
                <ArrowRightLeft className="h-4 w-4 text-primary" />
                <h2 className="text-[15px] font-medium">
                  Migrate {migrateTarget.name}
                </h2>
              </div>
              <button
                type="button"
                aria-label="Close migrate dialog"
                onClick={() => setMigrateTarget(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <p className="text-[11.5px] text-muted-foreground">
              Move sandbox <span className="font-mono text-foreground">{migrateTarget.name}</span> to a target worker node or placement pool.
            </p>
            <div className="space-y-3 text-[12px]">
              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  Target Worker Node
                </label>
                <select
                  aria-label="Target Worker Node"
                  value={migrateWorkerId}
                  onChange={(e) => setMigrateWorkerId(e.target.value)}
                  className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="">Auto-select in target pool</option>
                  {workers
                    .filter((w) => w.id !== migrateTarget.worker_id)
                    .map((w) => (
                      <option key={w.id} value={w.id}>
                        {w.name} ({w.pool_id} · {w.status})
                      </option>
                    ))}
                </select>
              </div>
              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  Target Pool
                </label>
                <select
                  aria-label="Target Pool"
                  value={migratePoolId}
                  onChange={(e) => setMigratePoolId(e.target.value)}
                  className="h-8 w-full border border-border bg-background px-2 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="">Keep current / match worker</option>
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
              <label className="flex items-start gap-2 rounded-md border border-border bg-secondary/20 px-3 py-2 text-xs cursor-pointer">
                <input
                  type="checkbox"
                  checked={migrateStart}
                  onChange={(e) => setMigrateStart(e.target.checked)}
                  className="mt-0.5 h-3.5 w-3.5 rounded border-border accent-primary"
                />
                <span>
                  <span className="font-medium text-foreground block">
                    Start on target after migration
                  </span>
                  <span className="text-[11px] text-muted-foreground">
                    {migrateTarget.status === 'running'
                      ? 'Pre-copies disk online, stops briefly for final delta sync, and starts on the target node when checked.'
                      : 'Transfers the sandbox disk cleanly to the target node.'}
                  </span>
                </span>
              </label>
            </div>
            <div className="flex justify-end gap-2 pt-2 border-t border-border">
              <button
                type="button"
                onClick={() => setMigrateTarget(null)}
                className="h-8 border border-border px-3 text-[12px] text-muted-foreground hover:text-foreground"
              >
                Cancel
              </button>
              <button
                type="submit"
                className="h-8 bg-primary px-3.5 text-[12px] font-medium text-primary-foreground hover:bg-primary-hover"
              >
                Migrate Sandbox
              </button>
            </div>
          </form>
        </div>
      )}

      <BulkDeleteVMDialog
        vms={selectedVMs}
        open={bulkDeleteOpen}
        onOpenChange={setBulkDeleteOpen}
        onConfirm={executeBulkDelete}
      />

      <UnprotectVMDialog
        vms={unprotectTargets}
        open={unprotectOpen}
        onOpenChange={setUnprotectOpen}
        onConfirm={confirmUnprotect}
      />

      <CloneVMDialog
        vm={cloneTarget}
        open={cloneTarget !== null}
        onOpenChange={(open) => !open && setCloneTarget(null)}
        onCloned={() => onRefresh?.()}
      />

      <CreateSnapshotDialog
        vm={snapshotTarget}
        open={snapshotTarget !== null}
        onOpenChange={(open) => !open && setSnapshotTarget(null)}
        onCreated={() => onRefresh?.()}
      />
      <SandboxOptionsDialog
        vm={liveOptionsTarget}
        open={liveOptionsTarget !== null}
        onOpenChange={(open) => !open && setOptionsTarget(null)}
        workers={workers}
        pools={pools}
        volumes={volumes}
        portForwards={portForwards}
        isAdmin={isAdmin}
        onRun={onRun}
        onStop={(vm) => setStopConfirmTargets([vm])}
        onResume={onResume}
        onRestart={handleRestartVM}
        onDelete={onDelete}
        onSnapshot={setSnapshotTarget}
        onClone={setCloneTarget}
        onResize={openResizeModal}
        onMigrate={openMigrateModal}
        onToggleProtection={toggleProtection}
        onInspectJson={onInspect}
        onRefresh={onRefresh}
      />
    </div>
  );
}
