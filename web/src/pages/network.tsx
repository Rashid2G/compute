import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Activity,
  Globe,
  Lock,
  Network,
  Plus,
  RotateCw,
  Shield,
  Trash2,
  X,
} from 'lucide-react';
import { toast } from 'sonner';

import { api, errorMessage } from '@/lib/api';
import { formatRelativeTime } from '@/lib/format';
import type {
  NetworkAllocation,
  NetworkConfig,
  NetworkInspectResult,
  PortForwardRecord,
  VM,
} from '@/lib/types';
import type {
  NetworkAllocationResponse,
  NetworkCreateRequest,
  NetworkResponse,
} from '@/lib/types.generated';
import { cn } from '@/lib/utils';

type NetworkDetailResult = NetworkResponse & {
  allocations?: NetworkAllocationResponse[];
  dns_names?: string[];
};

interface NetworkPageProps {
  allocations: NetworkAllocation[];
  networkConfig: NetworkConfig | null;
  portForwards?: PortForwardRecord[];
  networks?: NetworkResponse[];
  vms?: VM[];
  onRefresh: () => void;
  onNetworksChanged?: () => void;
  embedded?: boolean;
}

function usableSubnetIPs(cidr?: string | null): number {
  const raw = (cidr || '').trim();
  const slashIdx = raw.indexOf('/');
  if (slashIdx === -1) return 253;
  const prefix = Number(raw.slice(slashIdx + 1));
  if (!Number.isInteger(prefix) || prefix < 8 || prefix > 30) return 253;
  return Math.max(1, Math.pow(2, 32 - prefix) - 3);
}

function formatRuntimeLabel(runtime?: string): string {
  const r = (runtime || '').trim().toLowerCase();
  if (r === 'firecracker' || r === 'fc') return 'FC';
  if (r === 'qemu') return 'QEMU';
  if (r === 'podman') return 'Podman';
  return runtime ? runtime.toUpperCase() : '—';
}

function isAirgappedMode(mode?: string): boolean {
  const m = (mode || '').trim().toLowerCase();
  return m === 'none' || m === 'airgapped' || m === 'isolated';
}

export function NetworkPage({
  allocations,
  networkConfig,
  portForwards: portForwardsProp,
  networks: networksProp,
  vms: vmsProp,
  onRefresh,
  onNetworksChanged,
  embedded = false,
}: NetworkPageProps) {
  const [subTab, setSubTab] = useState<'leases' | 'port-forwarding'>('leases');
  const [pruning, setPruning] = useState(false);

  const [inspectResult, setInspectResult] =
    useState<NetworkInspectResult | null>(null);
  const [inspectingId, setInspectingId] = useState<string | null>(null);

  const [portForwards, setPortForwards] = useState<PortForwardRecord[]>(
    () => portForwardsProp ?? [],
  );
  const [fetchedVMs, setFetchedVMs] = useState<VM[]>([]);
  const [addPfOpen, setAddPfOpen] = useState(false);
  const [pfGuestPort, setPfGuestPort] = useState(8080);
  const [pfVmId, setPfVmId] = useState('');
  const [pfProto, setPfProto] = useState('tcp');
  const [pfPublic, setPfPublic] = useState(true);

  // Virtual networks (Shared Subnets) state
  const [networks, setNetworks] = useState<NetworkResponse[]>(
    () => networksProp ?? [],
  );
  const [createNetOpen, setCreateNetOpen] = useState(false);
  const [newNetName, setNewNetName] = useState('');
  const [newNetCidr, setNewNetCidr] = useState('');
  const [newNetEgress, setNewNetEgress] = useState<'nat' | 'none'>('nat');
  const [newNetDns, setNewNetDns] = useState(true);

  const [inspectNetDetail, setInspectNetDetail] =
    useState<NetworkDetailResult | null>(null);
  const [inspectingNetId, setInspectingNetId] = useState<string | null>(null);

  const [deleteNetTarget, setDeleteNetTarget] =
    useState<NetworkResponse | null>(null);
  const [deleteNetForce, setDeleteNetForce] = useState(false);

  const hasPortForwardsPropRef = useRef(portForwardsProp !== undefined);
  hasPortForwardsPropRef.current = portForwardsProp !== undefined;

  const hasNetworksPropRef = useRef(networksProp !== undefined);
  hasNetworksPropRef.current = networksProp !== undefined;

  useEffect(() => {
    if (portForwardsProp !== undefined) {
      setPortForwards(portForwardsProp);
    }
  }, [portForwardsProp]);

  useEffect(() => {
    if (networksProp !== undefined) {
      setNetworks(networksProp);
    }
  }, [networksProp]);

  useEffect(() => {
    if (vmsProp !== undefined || typeof api.listVMs !== 'function') return;
    void api
      .listVMs()
      .then((list) => setFetchedVMs(list || []))
      .catch(() => setFetchedVMs([]));
  }, [vmsProp, addPfOpen]);

  const targetSandboxes = useMemo(() => {
    const map = new Map<string, { id: string; name: string; ip_address: string }>();
    const allVMs = vmsProp ?? fetchedVMs;
    for (const v of allVMs) {
      if (v.owner_id === 'jobs' || v.name?.startsWith('job-')) continue;
      map.set(v.id, {
        id: v.id,
        name: v.name || v.id,
        ip_address: v.ip_address || '',
      });
    }
    for (const a of allocations) {
      if (!map.has(a.vm_id)) {
        map.set(a.vm_id, {
          id: a.vm_id,
          name: a.vm_name || a.vm_id,
          ip_address: a.ip_address || '',
        });
      }
    }
    return Array.from(map.values());
  }, [vmsProp, fetchedVMs, allocations]);

  const usableIPs = useMemo(
    () =>
      usableSubnetIPs(
        networkConfig?.subnet_cidr || networkConfig?.subnet || '172.16.0.0/24',
      ),
    [networkConfig],
  );

  const loadPortForwards = useCallback(async (force = false) => {
    if (!force && hasPortForwardsPropRef.current) return;
    try {
      const list = await api.listPortForwards();
      setPortForwards(list || []);
    } catch {
      // Ignore if empty
    }
  }, []);

  const loadNetworks = useCallback(async (force = false) => {
    if (!force && hasNetworksPropRef.current) return;
    try {
      const list = await api.listNetworks();
      setNetworks(Array.isArray(list) ? list : []);
    } catch {
      // Ignore if endpoint unavailable on older daemons/mocks
    }
  }, []);

  useEffect(() => {
    void loadPortForwards();
    void loadNetworks();
  }, [loadPortForwards, loadNetworks]);

  async function handlePrune() {
    setPruning(true);
    const toastID = toast.loading('Pruning orphaned TAP interfaces…');
    try {
      const res = await api.pruneNetwork();
      const count = res.pruned_taps?.length ?? 0;
      toast.success(
        count > 0
          ? `Pruned ${count} orphaned TAP interface(s)`
          : '0 orphaned TAP interfaces found · Bridge clean',
        { id: toastID },
      );
      onRefresh();
    } catch (err) {
      toast.error(errorMessage(err), { id: toastID });
    } finally {
      setPruning(false);
    }
  }

  async function handleInspect(vmId: string) {
    setInspectingId(vmId);
    try {
      const res = await api.inspectNetwork(vmId);
      setInspectResult(res);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setInspectingId(null);
    }
  }

  async function handleInspectNetwork(net: NetworkResponse) {
    const key = net.id || net.name;
    setInspectingNetId(key);
    try {
      const detail = (await api.getNetwork(key)) as NetworkDetailResult;
      setInspectNetDetail(detail);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setInspectingNetId(null);
    }
  }

  function handleCreateNetwork(e: React.FormEvent) {
    e.preventDefault();
    const name = newNetName.trim();
    if (!name) return;

    const payload: NetworkCreateRequest = {
      name,
      egress_mode: newNetEgress,
      dns_enabled: newNetDns,
    };
    const trimmedCidr = newNetCidr.trim();
    if (trimmedCidr) {
      payload.cidr = trimmedCidr;
    }

    setCreateNetOpen(false);
    setNewNetName('');
    setNewNetCidr('');
    setNewNetEgress('nat');
    setNewNetDns(true);

    const toastID = toast.loading(`Creating network "${name}"…`);
    void api
      .createNetwork(payload)
      .then(async () => {
        toast.success(`Created network "${name}"`, { id: toastID });
        await loadNetworks(true);
        onNetworksChanged?.();
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(errorMessage(err), { id: toastID });
      });
  }

  function handleConfirmDeleteNetwork(e: React.FormEvent) {
    e.preventDefault();
    if (!deleteNetTarget) return;
    const target = deleteNetTarget;
    const force = deleteNetForce;
    setDeleteNetTarget(null);
    setDeleteNetForce(false);

    const toastID = toast.loading(`Deleting network "${target.name}"…`);
    void api
      .deleteNetwork(target.id || target.name, force)
      .then(async () => {
        toast.success(`Deleted network "${target.name}"`, { id: toastID });
        if (inspectNetDetail?.id === target.id) {
          setInspectNetDetail(null);
        }
        await loadNetworks(true);
        onNetworksChanged?.();
        onRefresh?.();
      })
      .catch((err) => {
        const msg = errorMessage(err);
        toast.error(msg, { id: toastID });
      });
  }

  function handleCreatePortForward(e: React.FormEvent) {
    e.preventDefault();
    if (!pfVmId) return;
    const vmTarget = targetSandboxes.find((s) => s.id === pfVmId);
    const payload = {
      guest_port: pfGuestPort,
      vm_id: pfVmId,
      vm_name: vmTarget?.name || pfVmId,
      protocol: pfProto,
      public: pfPublic,
    };
    setAddPfOpen(false);

    const label = `:${pfGuestPort}`;
    const toastID = toast.loading(`Adding exposure ${label}…`);
    void api
      .createPortForward(payload)
      .then(async () => {
        toast.success(`Added exposure ${label}`, { id: toastID });
        await loadPortForwards(true);
        onRefresh?.();
      })
      .catch((err) => {
        toast.error(errorMessage(err), { id: toastID });
      });
  }

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        {!embedded ? (
          <div>
            <h1 className="font-display text-[22px] font-medium tracking-tight text-foreground">
              Networks
            </h1>
            <p className="text-[12px] text-muted-foreground">
              Isolated-by-default sandboxes, shared virtual subnets, bridge
              topology ({networkConfig?.bridge_name || 'fcbr0'}), TAP leases,
              and DNAT port-forwarding rules.
            </p>
          </div>
        ) : (
          <div>
            <h2 className="text-[14px] font-medium text-foreground">
              Virtual Networks, Bridge Topology &amp; NAT Port Forwarding
            </h2>
            <p className="text-[12px] text-muted-foreground">
              Shared virtual subnets, Linux bridge topology (
              {networkConfig?.bridge_name || 'fcbr0'}), TAP interface leases,
              and DNAT port-forwarding rules.
            </p>
          </div>
        )}

        <div className="flex items-center gap-2">
          <button
            type="button"
            disabled={pruning}
            onClick={() => void handlePrune()}
            className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40 disabled:opacity-50"
          >
            {pruning ? 'Pruning…' : 'Prune Orphaned TAPs'}
          </button>
          <button
            type="button"
            onClick={() => {
              onRefresh();
              void loadPortForwards(true);
              void loadNetworks(true);
            }}
            className="flex h-8 items-center gap-1.5 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
          >
            <RotateCw className="h-3.5 w-3.5" />
            <span>Reconcile Bridge</span>
          </button>
          <button
            type="button"
            onClick={() => setCreateNetOpen(true)}
            className="flex h-8 items-center gap-1.5 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground"
          >
            <Plus className="h-3.5 w-3.5" />
            <span>Create Network</span>
          </button>
        </div>
      </div>

      {/* Isolated-by-Default Model Info Banner */}
      <div className="flex items-start gap-3 border border-border bg-muted/20 px-4 py-3 text-[12px]">
        <Shield className="mt-0.5 h-4 w-4 shrink-0 text-primary" />
        <div className="space-y-0.5">
          <div className="font-medium text-foreground">
            Isolated-by-Default Networking (
            <code className="font-mono text-[11.5px]">cmpbr-iso</code>)
          </div>
          <p className="text-muted-foreground leading-relaxed">
            By default, every sandbox launches on an isolated network (
            <code className="font-mono text-[11px] text-foreground">
              cmpbr-iso
            </code>
            ) and cannot reach other sandboxes across hosts or accounts. Create
            a <span className="text-foreground font-medium">Shared Subnet</span>{' '}
            below to give selected Firecracker, QEMU, and Podman sandboxes
            private L3/WireGuard connectivity, optional airgapped egress, and
            internal{' '}
            <code className="font-mono text-[11px] text-foreground">
              &lt;name&gt;.&lt;net&gt;.internal
            </code>{' '}
            DNS discovery.
          </p>
        </div>
      </div>

      {/* Shared Subnets (Virtual Networks) Section */}
      <section className="space-y-3" aria-label="Shared Subnets">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="text-[14.5px] font-medium text-foreground">
              Shared Subnets (Virtual Networks)
            </h2>
            <p className="text-[11.5px] text-muted-foreground">
              Multi-host overlay subnets with master-managed IPAM, VXLAN/WireGuard
              VNI isolation, and optional internal DNS.
            </p>
          </div>
          <span className="border border-border bg-muted/30 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
            {networks.length} subnet{networks.length === 1 ? '' : 's'}
          </span>
        </div>

        <div className="border border-border bg-background overflow-x-auto">
          <table className="w-full border-collapse text-left text-[12px]">
            <thead>
              <tr className="border-b border-border bg-muted/30 text-[11.5px] text-muted-foreground">
                <th className="py-2.5 px-3 font-normal">Name</th>
                <th className="py-2.5 px-3 font-normal">CIDR</th>
                <th className="py-2.5 px-3 font-normal">Gateway</th>
                <th className="py-2.5 px-3 font-normal">VNI</th>
                <th className="py-2.5 px-3 font-normal">Egress</th>
                <th className="py-2.5 px-3 font-normal">DNS</th>
                <th className="py-2.5 px-3 font-normal">Attached</th>
                <th className="py-2.5 px-3 text-right font-normal">Actions</th>
              </tr>
            </thead>
            {networks.length === 0 ? (
              <tbody>
                <tr>
                  <td
                    colSpan={8}
                    className="py-12 text-center text-muted-foreground"
                  >
                    <Network className="mx-auto h-6 w-6 text-muted-foreground/50 mb-2" />
                    <div className="text-[12.5px] text-foreground/80">
                      No shared subnets created yet.
                    </div>
                    <div className="text-[11.5px] mt-0.5">
                      Sandboxes stay isolated on{' '}
                      <code className="font-mono">cmpbr-iso</code> until
                      attached to a virtual network.
                    </div>
                  </td>
                </tr>
              </tbody>
            ) : (
              <tbody className="divide-y divide-border font-mono text-[11.5px]">
                {networks.map((net) => {
                  const airgapped = isAirgappedMode(net.egress_mode);
                  const isInspecting =
                    inspectingNetId === (net.id || net.name);
                  return (
                    <tr key={net.id} className="hover:bg-muted/30">
                      <td className="py-2.5 px-3">
                        <div className="font-sans font-medium text-foreground">
                          {net.name}
                        </div>
                        <div className="text-[10px] text-muted-foreground">
                          {net.id}
                        </div>
                      </td>
                      <td className="py-2.5 px-3 text-foreground">
                        {net.cidr}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {net.gateway_ip}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground tabular">
                        {net.vni}
                      </td>
                      <td className="py-2.5 px-3">
                        <span
                          className={cn(
                            'inline-flex items-center gap-1 border px-1.5 py-0.5 text-[10px] uppercase',
                            airgapped
                              ? 'border-warning/40 bg-warning/10 text-warning'
                              : 'border-success/40 bg-success/10 text-success',
                          )}
                        >
                          {airgapped ? (
                            <Lock className="h-2.5 w-2.5" />
                          ) : (
                            <Globe className="h-2.5 w-2.5" />
                          )}
                          {airgapped ? 'Airgapped' : 'NAT'}
                        </span>
                      </td>
                      <td className="py-2.5 px-3">
                        <span
                          className={cn(
                            'border px-1.5 py-0.5 text-[10px] uppercase',
                            net.dns_enabled
                              ? 'border-border bg-muted/40 text-foreground'
                              : 'border-border bg-background text-muted-foreground',
                          )}
                        >
                          {net.dns_enabled ? 'DNS' : 'Off'}
                        </span>
                      </td>
                      <td className="py-2.5 px-3 tabular text-foreground">
                        {net.allocations_count}
                      </td>
                      <td className="py-2.5 px-3 text-right">
                        <div className="inline-flex items-center gap-1.5">
                          <button
                            type="button"
                            onClick={() => void handleInspectNetwork(net)}
                            className="border border-border px-2 py-0.5 text-[11px] text-foreground hover:border-primary"
                          >
                            {isInspecting ? 'Loading…' : 'Inspect'}
                          </button>
                          <button
                            type="button"
                            title={`Delete network ${net.name}`}
                            aria-label={`Delete network ${net.name}`}
                            onClick={() => {
                              setDeleteNetTarget(net);
                              setDeleteNetForce(false);
                            }}
                            className="border border-border p-1 text-muted-foreground hover:text-destructive"
                          >
                            <Trash2 className="h-3 w-3" />
                          </button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            )}
          </table>
        </div>

        {/* Network Inspect Panel */}
        {inspectNetDetail && (
          <div
            className="border border-primary bg-background p-4 space-y-3"
            aria-label={`Inspect network ${inspectNetDetail.name}`}
          >
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border pb-2.5">
              <div className="flex items-center gap-2 font-mono text-[12px]">
                <Network className="h-4 w-4 text-primary" />
                <span className="font-sans text-[13px] font-medium text-foreground">
                  {inspectNetDetail.name}
                </span>
                <span className="text-muted-foreground">
                  ({inspectNetDetail.cidr} · GW {inspectNetDetail.gateway_ip} ·
                  VNI {inspectNetDetail.vni})
                </span>
              </div>
              <button
                type="button"
                aria-label="Close network inspection"
                onClick={() => setInspectNetDetail(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            {inspectNetDetail.allocations &&
            inspectNetDetail.allocations.length > 0 ? (
              <div className="overflow-x-auto border border-border">
                <table className="w-full border-collapse text-left text-[11.5px] font-mono">
                  <thead>
                    <tr className="border-b border-border bg-muted/30 font-sans text-[11px] text-muted-foreground">
                      <th className="py-2 px-3 font-normal">Sandbox</th>
                      <th className="py-2 px-3 font-normal">Runtime</th>
                      <th className="py-2 px-3 font-normal">Node</th>
                      <th className="py-2 px-3 font-normal">IPv4</th>
                      <th className="py-2 px-3 font-normal">MAC</th>
                      <th className="py-2 px-3 font-normal">Internal DNS</th>
                    </tr>
                  </thead>
                  <tbody className="divide-y divide-border">
                    {inspectNetDetail.allocations.map((alloc) => {
                      const dnsName =
                        inspectNetDetail.dns_enabled && alloc.vm_name
                          ? `${alloc.vm_name}.${inspectNetDetail.name}.internal`
                          : '—';
                      return (
                        <tr key={alloc.id} className="hover:bg-muted/20">
                          <td className="py-2 px-3">
                            <div className="font-sans font-medium text-foreground">
                              {alloc.vm_name || alloc.vm_id}
                            </div>
                            <div className="text-[10px] text-muted-foreground">
                              {alloc.vm_id}
                            </div>
                          </td>
                          <td className="py-2 px-3">
                            <span className="border border-border bg-muted/30 px-1.5 py-0.5 text-[10px] text-foreground">
                              {formatRuntimeLabel(alloc.runtime)}
                            </span>
                          </td>
                          <td className="py-2 px-3 text-muted-foreground">
                            {alloc.node_id || 'local'}
                          </td>
                          <td className="py-2 px-3 text-foreground">
                            {alloc.ip}
                          </td>
                          <td className="py-2 px-3 text-muted-foreground">
                            {alloc.mac}
                          </td>
                          <td className="py-2 px-3 text-[color:var(--link)]">
                            {dnsName}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            ) : (
              <div className="py-4 text-center text-[12px] text-muted-foreground">
                No sandboxes currently attached to{' '}
                <span className="font-mono text-foreground">
                  {inspectNetDetail.name}
                </span>
                .
              </div>
            )}

            {inspectNetDetail.dns_names &&
              inspectNetDetail.dns_names.length > 0 && (
                <div className="flex flex-wrap items-center gap-1.5 pt-1 text-[11px] font-mono">
                  <span className="font-sans text-muted-foreground mr-1">
                    DNS Records:
                  </span>
                  {inspectNetDetail.dns_names.map((dn) => (
                    <span
                      key={dn}
                      className="border border-border bg-muted/30 px-1.5 py-0.5 text-foreground"
                    >
                      {dn}
                    </span>
                  ))}
                </div>
              )}
          </div>
        )}
      </section>

      {/* Bridge Topology Summary Bar */}
      <div className="grid grid-cols-1 sm:grid-cols-4 border border-border bg-background divide-y sm:divide-y-0 sm:divide-x divide-border font-mono text-xs">
        <div className="p-3.5 space-y-1">
          <div className="text-muted-foreground text-[10px] uppercase">
            Bridge Device
          </div>
          <div className="text-[13px] font-medium text-foreground">
            {networkConfig?.bridge_name || 'fcbr0'} (
            {networkConfig?.mode || 'nat'})
          </div>
          <div className="text-muted-foreground text-[11px]">
            IPv4 Forwarding Enabled
          </div>
        </div>
        <div className="p-3.5 space-y-1">
          <div className="text-muted-foreground text-[10px] uppercase">
            Subnet &amp; Gateway
          </div>
          <div className="text-[13px] font-medium text-foreground">
            {networkConfig?.subnet ||
              networkConfig?.subnet_cidr ||
              '172.16.0.0/24'}
          </div>
          <div className="text-muted-foreground text-[11px]">
            Gateway: {networkConfig?.bridge_ip || '172.16.0.1'}
          </div>
        </div>
        <div className="p-3.5 space-y-1">
          <div className="text-muted-foreground text-[10px] uppercase">
            IP Leases
          </div>
          <div className="text-[13px] font-medium text-foreground tabular">
            {allocations.length} / {usableIPs} IPs
          </div>
          <div className="text-success text-[11px]">
            Live SQLite IPAM Allocations
          </div>
        </div>
        <div className="p-3.5 space-y-1">
          <div className="text-muted-foreground text-[10px] uppercase">
            DNAT Port Forwards
          </div>
          <div className="text-[13px] font-medium text-foreground tabular">
            {portForwards.length} {portForwards.length === 1 ? 'rule' : 'rules'}
          </div>
          <div className="text-muted-foreground text-[11px]">
            Host ingress routing
          </div>
        </div>
      </div>

      {/* Sub-navigation */}
      <div className="flex items-center justify-between border-b border-border">
        <div className="flex items-center">
          <button
            type="button"
            onClick={() => setSubTab('leases')}
            className={cn(
              'border-b-2 px-4 py-2 text-[12.5px] transition-colors',
              subTab === 'leases'
                ? 'border-primary text-foreground font-medium'
                : 'border-transparent text-muted-foreground hover:text-foreground',
            )}
          >
            IP &amp; TAP Leases ({allocations.length})
          </button>
          <button
            type="button"
            onClick={() => setSubTab('port-forwarding')}
            className={cn(
              'border-b-2 px-4 py-2 text-[12.5px] transition-colors',
              subTab === 'port-forwarding'
                ? 'border-primary text-foreground font-medium'
                : 'border-transparent text-muted-foreground hover:text-foreground',
            )}
          >
            DNAT Port Forwarding ({portForwards.length})
          </button>
        </div>

        {subTab === 'port-forwarding' && (
          <button
            type="button"
            onClick={() => setAddPfOpen((v) => !v)}
            className="flex h-7 items-center gap-1 bg-primary hover:bg-primary-hover px-2.5 text-[11.5px] font-medium text-primary-foreground"
          >
            <Plus className="h-3 w-3" />
            <span>Add Port Rule</span>
          </button>
        )}
      </div>

      {subTab === 'leases' && (
        <div className="space-y-4">
          <div className="border border-border bg-background overflow-x-auto">
            <table className="w-full border-collapse text-left text-[12px]">
              <thead>
                <tr className="border-b border-border bg-muted/30 text-[11.5px] text-muted-foreground">
                  <th className="py-2.5 px-3 font-normal">Sandbox</th>
                  <th className="py-2.5 px-3 font-normal">Internal IPv4</th>
                  <th className="py-2.5 px-3 font-normal">Public IP / NAT</th>
                  <th className="py-2.5 px-3 font-normal">MAC Address</th>
                  <th className="py-2.5 px-3 font-normal">TAP Interface</th>
                  <th className="py-2.5 px-3 font-normal">Sandbox Access</th>
                  <th className="py-2.5 px-3 font-normal">State</th>
                  <th className="py-2.5 px-3 text-right font-normal">
                    Actions
                  </th>
                </tr>
              </thead>
              {allocations.length === 0 ? (
                <tbody>
                  <tr>
                    <td
                      colSpan={8}
                      className="py-16 text-center text-muted-foreground"
                    >
                      <Network className="mx-auto h-7 w-7 text-muted-foreground/50 mb-2" />
                      <div className="text-[12.5px]">
                        No active network IP/TAP leases allocated.
                      </div>
                    </td>
                  </tr>
                </tbody>
              ) : (
                <tbody className="divide-y divide-border font-mono text-[11.5px]">
                  {allocations.map((lease) => (
                    <tr key={lease.vm_id} className="hover:bg-muted/30">
                      <td className="py-2.5 px-3 font-sans font-medium text-foreground">
                        {lease.vm_name}
                      </td>
                      <td className="py-2.5 px-3 text-foreground">
                        {lease.ip_address}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {lease.public_ip ||
                          (lease.public_ip_enabled
                            ? 'SNAT Egress'
                            : 'Isolated')}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {lease.mac_address}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {lease.tap_device}
                      </td>
                      <td className="py-2.5 px-3">
                        <span className="border border-border bg-muted/40 px-1.5 py-0.5 text-[10px]">
                          {lease.network_isolation === 'isolated'
                            ? 'Isolated'
                            : 'Account'}
                        </span>
                      </td>
                      <td className="py-2.5 px-3">
                        <span className="border border-border bg-muted/40 px-1.5 py-0.5 text-[10px] uppercase">
                          {lease.status}
                        </span>
                      </td>
                      <td className="py-2.5 px-3 text-right">
                        <button
                          type="button"
                          onClick={() => void handleInspect(lease.vm_id)}
                          className="border border-border px-2 py-0.5 text-[11px] text-foreground hover:border-primary"
                        >
                          {inspectingId === lease.vm_id
                            ? 'Probing…'
                            : 'Inspect'}
                        </button>
                      </td>
                    </tr>
                  ))}
                </tbody>
              )}
            </table>
          </div>

          {inspectResult && (
            <div className="border border-primary bg-background p-4 space-y-2 font-mono text-[11.5px]">
              <div className="flex items-center justify-between">
                <div className="flex items-center gap-2">
                  <Activity className="h-3.5 w-3.5 text-[color:var(--link)]" />
                  <span className="text-foreground font-medium">
                    Network Inspection: {inspectResult.vm_name} (
                    {inspectResult.ip_address})
                  </span>
                </div>
                <button
                  type="button"
                  onClick={() => setInspectResult(null)}
                  className="text-muted-foreground hover:text-foreground"
                >
                  <X className="h-4 w-4" />
                </button>
              </div>
              <div className="grid grid-cols-2 sm:grid-cols-5 gap-3 pt-1">
                <div>
                  <span className="text-muted-foreground block text-[10.5px]">
                    Bridge
                  </span>
                  <span>{inspectResult.bridge_name}</span>
                </div>
                <div>
                  <span className="text-muted-foreground block text-[10.5px]">
                    Gateway
                  </span>
                  <span>{inspectResult.gateway}</span>
                </div>
                <div>
                  <span className="text-muted-foreground block text-[10.5px]">
                    TAP Device
                  </span>
                  <span>{inspectResult.tap_device}</span>
                </div>
                <div>
                  <span className="text-muted-foreground block text-[10.5px]">
                    Sandbox Access
                  </span>
                  <span>
                    {inspectResult.network_isolation === 'isolated'
                      ? 'Isolated (own only)'
                      : 'Account sandboxes'}
                  </span>
                </div>
                <div>
                  <span className="text-muted-foreground block text-[10.5px]">
                    Connectivity
                  </span>
                  <span className="text-success">
                    {inspectResult.connectivity}
                  </span>
                </div>
              </div>
            </div>
          )}
        </div>
      )}

      {subTab === 'port-forwarding' && (
        <div className="space-y-4">
          {addPfOpen && (
            <form
              onSubmit={handleCreatePortForward}
              className="border border-border bg-muted/15 p-4 space-y-3"
            >
              <div className="text-[13px] font-medium text-foreground">
                Add Port Exposure
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-4">
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Target Sandbox
                  </label>
                  <select
                    aria-label="Sandbox to forward"
                    value={pfVmId}
                    onChange={(e) => setPfVmId(e.target.value)}
                    required
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground"
                  >
                    <option value="">Select sandbox…</option>
                    {targetSandboxes.map((s) => (
                      <option key={s.id} value={s.id}>
                        {s.name}{s.ip_address ? ` (${s.ip_address})` : ''}
                      </option>
                    ))}
                  </select>
                </div>
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Guest Port
                  </label>
                  <input
                    type="number"
                    aria-label="Guest port"
                    value={pfGuestPort}
                    onChange={(e) => setPfGuestPort(Number(e.target.value))}
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground"
                  />
                </div>
                <div>
                  <label className="block text-[11px] text-muted-foreground mb-1">
                    Protocol
                  </label>
                  <select
                    aria-label="Forwarding protocol"
                    value={pfProto}
                    onChange={(e) => setPfProto(e.target.value)}
                    className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground"
                  >
                    <option value="tcp">TCP</option>
                  </select>
                </div>
              </div>
              <label className="flex items-center gap-2 text-[11px] text-muted-foreground">
                <input
                  type="checkbox"
                  checked={pfPublic}
                  onChange={(e) => setPfPublic(e.target.checked)}
                  className="h-3.5 w-3.5 border border-border"
                />
                Public URL (anyone with the link can reach it)
              </label>
              <div className="flex justify-end gap-2">
                <button
                  type="button"
                  onClick={() => setAddPfOpen(false)}
                  className="h-8 border border-border px-3 text-[12px] text-muted-foreground"
                >
                  Cancel
                </button>
                <button
                  type="submit"
                  className="h-8 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground"
                >
                  Save Exposure
                </button>
              </div>
            </form>
          )}

          <div className="border border-border bg-background overflow-x-auto">
            <table className="w-full border-collapse text-left text-[12px]">
              <thead>
                <tr className="border-b border-border bg-muted/30 text-[11.5px] text-muted-foreground">
                  <th className="py-2.5 px-3 font-normal">Protocol</th>
                  <th className="py-2.5 px-3 font-normal">Serve Port</th>
                  <th className="py-2.5 px-3 font-normal">Sandbox</th>
                  <th className="py-2.5 px-3 font-normal">Guest Port</th>
                  <th className="py-2.5 px-3 font-normal">Access</th>
                  <th className="py-2.5 px-3 font-normal">Public URL</th>
                  <th className="py-2.5 px-3 font-normal">Created</th>
                  <th className="py-2.5 px-3 text-right font-normal">
                    Actions
                  </th>
                </tr>
              </thead>
              {portForwards.length === 0 ? (
                <tbody>
                  <tr>
                    <td
                      colSpan={8}
                      className="py-12 text-center text-muted-foreground"
                    >
                      No port exposures configured.
                    </td>
                  </tr>
                </tbody>
              ) : (
                <tbody className="divide-y divide-border font-mono text-[11.5px]">
                  {portForwards.map((pf) => (
                    <tr key={pf.id} className="hover:bg-muted/30">
                      <td className="py-2.5 px-3">{pf.protocol}</td>
                      <td className="py-2.5 px-3 text-foreground font-medium">
                        {pf.host_port > 0 ? `:${pf.host_port}` : 'subdomain'}
                      </td>
                      <td className="py-2.5 px-3 text-foreground">
                        {pf.vm_name || pf.vm_id}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        :{pf.guest_port}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {pf.public ? 'public' : 'private'}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {pf.public_url ? (
                          <a
                            href={pf.public_url}
                            target="_blank"
                            rel="noreferrer"
                            className="text-[color:var(--link)] hover:underline"
                          >
                            {pf.public_url}
                          </a>
                        ) : (
                          '-'
                        )}
                      </td>
                      <td className="py-2.5 px-3 text-muted-foreground">
                        {formatRelativeTime(pf.created_at)}
                      </td>
                      <td className="py-2.5 px-3 text-right">
                        <button
                          type="button"
                          title="Delete port-forward rule"
                          aria-label="Delete port-forward rule"
                          onClick={() => {
                            void api
                              .deletePortForward(pf.id)
                              .then(async () => {
                                toast.success('Deleted port forward rule');
                                await loadPortForwards(true);
                                onRefresh?.();
                              })
                              .catch((err) => toast.error(errorMessage(err)));
                          }}
                          className="border border-border p-1 text-muted-foreground hover:text-destructive"
                        >
                          <Trash2 className="h-3 w-3" />
                        </button>
                      </td>
                    </tr>
                  ))}
                </tbody>
              )}
            </table>
          </div>
        </div>
      )}

      {/* Create Network Dialog */}
      {createNetOpen && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4"
          role="dialog"
          aria-modal="true"
          aria-label="Create Network"
        >
          <form
            onSubmit={handleCreateNetwork}
            className="w-full max-w-md border border-border bg-background p-5 space-y-4"
          >
            <div className="flex items-center justify-between border-b border-border pb-3">
              <div>
                <h3 className="text-[14px] font-medium text-foreground">
                  Create Virtual Network
                </h3>
                <p className="text-[11px] text-muted-foreground">
                  Provision a shared overlay subnet with automatic VNI and IPAM.
                </p>
              </div>
              <button
                type="button"
                aria-label="Close create network dialog"
                onClick={() => setCreateNetOpen(false)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="space-y-3 text-[12px]">
              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  Network Name
                </label>
                <input
                  type="text"
                  aria-label="Network name"
                  required
                  value={newNetName}
                  onChange={(e) => setNewNetName(e.target.value)}
                  placeholder="e.g. app-net"
                  className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                />
              </div>

              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  CIDR Block (optional)
                </label>
                <input
                  type="text"
                  aria-label="Network CIDR"
                  value={newNetCidr}
                  onChange={(e) => setNewNetCidr(e.target.value)}
                  placeholder="Auto-allocate /24 from 10.64.0.0/10"
                  className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                />
              </div>

              <div>
                <label className="block text-[11px] text-muted-foreground mb-1">
                  Egress Mode
                </label>
                <select
                  aria-label="Network egress mode"
                  value={newNetEgress}
                  onChange={(e) =>
                    setNewNetEgress(e.target.value as 'nat' | 'none')
                  }
                  className="h-8 w-full border border-border bg-background px-2.5 font-mono text-[12px] text-foreground focus:border-primary focus:outline-none"
                >
                  <option value="nat">NAT (Internet)</option>
                  <option value="none">Airgapped (None)</option>
                </select>
              </div>

              <label className="flex items-center gap-2 pt-1 text-foreground">
                <input
                  type="checkbox"
                  aria-label="Enable internal DNS"
                  checked={newNetDns}
                  onChange={(e) => setNewNetDns(e.target.checked)}
                  className="accent-primary"
                />
                <span>
                  Enable internal DNS (
                  <code className="font-mono text-[11px] text-muted-foreground">
                    &lt;name&gt;.&lt;net&gt;.internal
                  </code>
                  )
                </span>
              </label>
            </div>

            <div className="flex justify-end gap-2 border-t border-border pt-3">
              <button
                type="button"
                onClick={() => setCreateNetOpen(false)}
                className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
              >
                Cancel
              </button>
              <button
                type="submit"
                className="h-8 bg-primary hover:bg-primary-hover px-3 text-[12px] font-medium text-primary-foreground"
              >
                Create Network
              </button>
            </div>
          </form>
        </div>
      )}

      {/* Delete Network Confirmation Dialog */}
      {deleteNetTarget && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/50 p-4"
          role="dialog"
          aria-modal="true"
          aria-label="Delete Network"
        >
          <form
            onSubmit={handleConfirmDeleteNetwork}
            className="w-full max-w-md border border-border bg-background p-5 space-y-4"
          >
            <div className="flex items-center justify-between border-b border-border pb-3">
              <div>
                <h3 className="text-[14px] font-medium text-foreground">
                  Delete network &ldquo;{deleteNetTarget.name}&rdquo;?
                </h3>
                <p className="font-mono text-[11px] text-muted-foreground">
                  {deleteNetTarget.cidr} · {deleteNetTarget.allocations_count}{' '}
                  attached sandbox
                  {deleteNetTarget.allocations_count === 1 ? '' : 'es'}
                </p>
              </div>
              <button
                type="button"
                aria-label="Close delete network dialog"
                onClick={() => setDeleteNetTarget(null)}
                className="text-muted-foreground hover:text-foreground"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <div className="space-y-3 text-[12px] text-muted-foreground">
              <p>
                This removes the virtual subnet and releases its CIDR and VNI
                allocation.
              </p>
              {deleteNetTarget.allocations_count > 0 && (
                <label className="flex items-center gap-2 text-foreground">
                  <input
                    type="checkbox"
                    checked={deleteNetForce}
                    onChange={(e) => setDeleteNetForce(e.target.checked)}
                    className="accent-destructive"
                  />
                  <span>
                    Force delete ({deleteNetTarget.allocations_count} attached
                    allocation
                    {deleteNetTarget.allocations_count === 1 ? '' : 's'})
                  </span>
                </label>
              )}
            </div>

            <div className="flex justify-end gap-2 border-t border-border pt-3">
              <button
                type="button"
                onClick={() => setDeleteNetTarget(null)}
                className="h-8 border border-border bg-background px-3 text-[12px] text-foreground hover:bg-muted/40"
              >
                Cancel
              </button>
              <button
                type="submit"
                className="h-8 bg-destructive px-3 text-[12px] font-medium text-destructive-foreground hover:opacity-90"
              >
                Delete Network
              </button>
            </div>
          </form>
        </div>
      )}
    </div>
  );
}
