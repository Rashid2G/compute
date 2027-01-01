import { useCallback, useEffect, useRef, useState } from 'react';

import { api, APIRequestError, errorMessage, openWatchWebSocket } from '@/lib/api';
import type {
  Artifact,
  ClusterOverview,
  IngressRoute,
  Job,
  Migration,
  Network,
  Node,
  NodeList,
  ObjectKind,
  PortForward,
  Sandbox,
  Volume,
  WatchFrame,
} from '@/lib/types';

export interface ClusterState {
  overview: ClusterOverview | null;
  nodes: Node[];
  sandboxes: Sandbox[];
  networks: Network[];
  volumes: Volume[];
  jobs: Job[];
  artifacts: Artifact[];
  migrations: Migration[];
  ingressRoutes: IngressRoute[];
  portForwards: PortForward[];
  loading: boolean;
  error: string | null;
  wsConnected: boolean;
  resourceVersion: number;
  lastUpdated: Date | null;
  refresh: (silent?: boolean) => Promise<void>;
}

function upsertByID<T extends { id: string }>(list: T[], item: T): T[] {
  const idx = list.findIndex((x) => x.id === item.id);
  if (idx === -1) return [item, ...list];
  const next = list.slice();
  next[idx] = item;
  return next;
}

function removeByID<T extends { id: string }>(list: T[], id: string): T[] {
  const next = list.filter((x) => x.id !== id);
  return next.length === list.length ? list : next;
}

const POLL_INTERVAL_MS = 15_000;

const EMPTY_NODE_LIST: NodeList = { items: [], resource_version: 0, total: 0 };

export function useCluster({
  enabled,
  isAdmin = true,
}: {
  enabled: boolean;
  isAdmin?: boolean;
}): ClusterState {
  const [overview, setOverview] = useState<ClusterOverview | null>(null);
  const [nodes, setNodes] = useState<Node[]>([]);
  const [sandboxes, setSandboxes] = useState<Sandbox[]>([]);
  const [networks, setNetworks] = useState<Network[]>([]);
  const [volumes, setVolumes] = useState<Volume[]>([]);
  const [jobs, setJobs] = useState<Job[]>([]);
  const [artifacts, setArtifacts] = useState<Artifact[]>([]);
  const [migrations, setMigrations] = useState<Migration[]>([]);
  const [ingressRoutes, setIngressRoutes] = useState<IngressRoute[]>([]);
  const [portForwards, setPortForwards] = useState<PortForward[]>([]);
  const [loading, setLoading] = useState<boolean>(true);
  const [error, setError] = useState<string | null>(null);
  const [wsConnected, setWsConnected] = useState<boolean>(false);
  const [resourceVersion, setResourceVersion] = useState<number>(0);
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null);

  const rvRef = useRef<number>(0);
  const refreshTimerRef = useRef<number | null>(null);

  const refresh = useCallback(
    async (silent = false) => {
      if (!enabled) return;
      if (!silent) setLoading(true);
      try {
        const [
          ov,
          nodeList,
          sbxList,
          netList,
          volList,
          jobList,
          artList,
          migList,
          ingList,
          pfList,
        ] = await Promise.all([
          api.overview(),
          isAdmin
            ? api.listNodes().catch((err) => {
                if (err instanceof APIRequestError && err.status === 403) {
                  return EMPTY_NODE_LIST;
                }
                throw err;
              })
            : Promise.resolve(EMPTY_NODE_LIST),
          api.listSandboxes(),
          api.listNetworks(),
          api.listVolumes(),
          api.listJobs(),
          api.listArtifacts(),
          api.listMigrations(),
          api.listIngressRoutes(),
          api.listPortForwards(),
        ]);

        const maxRV = Math.max(
          ov.resource_version ?? 0,
          nodeList.resource_version ?? 0,
          sbxList.resource_version ?? 0,
          netList.resource_version ?? 0,
          volList.resource_version ?? 0,
          jobList.resource_version ?? 0,
          artList.resource_version ?? 0,
          migList.resource_version ?? 0,
          ingList.resource_version ?? 0,
          pfList.resource_version ?? 0,
        );

        setOverview(ov);
        setNodes(nodeList.items ?? []);
        setSandboxes(sbxList.items ?? []);
        setNetworks(netList.items ?? []);
        setVolumes(volList.items ?? []);
        setJobs(jobList.items ?? []);
        setArtifacts(artList.items ?? []);
        setMigrations(migList.items ?? []);
        setIngressRoutes(ingList.items ?? []);
        setPortForwards(pfList.items ?? []);
        setResourceVersion(maxRV);
        rvRef.current = maxRV;
        setLastUpdated(new Date());
        setError(null);
      } catch (err) {
        setError(errorMessage(err));
      } finally {
        setLoading(false);
      }
    },
    [enabled, isAdmin],
  );

  const scheduleOverviewRefresh = useCallback(() => {
    if (refreshTimerRef.current !== null) return;
    refreshTimerRef.current = window.setTimeout(() => {
      refreshTimerRef.current = null;
      void api
        .overview()
        .then((ov) => setOverview(ov))
        .catch(() => {
          // Next full poll will surface errors.
        });
    }, 300);
  }, []);

  const applyWatchFrame = useCallback(
    (frame: WatchFrame) => {
      if (!frame || frame.type === 'BOOKMARK') {
        if (frame?.resource_version && frame.resource_version > rvRef.current) {
          rvRef.current = frame.resource_version;
          setResourceVersion(frame.resource_version);
        }
        return;
      }

      if (frame.resource_version > rvRef.current) {
        rvRef.current = frame.resource_version;
        setResourceVersion(frame.resource_version);
      }

      const obj = frame.object as { id?: string } | undefined;
      const objId = frame.object_id || obj?.id;
      const isDelete = frame.type === 'DELETED';

      const updateKind = <T extends { id: string }>(
        setter: React.Dispatch<React.SetStateAction<T[]>>,
      ) => {
        if (isDelete) {
          if (objId) setter((prev) => removeByID(prev, objId));
        } else if (obj && obj.id) {
          setter((prev) => upsertByID(prev, obj as T));
        }
      };

      const kind: ObjectKind = frame.kind;
      switch (kind) {
        case 'Node':
          updateKind<Node>(setNodes);
          scheduleOverviewRefresh();
          break;
        case 'Sandbox':
          updateKind<Sandbox>(setSandboxes);
          scheduleOverviewRefresh();
          break;
        case 'Network':
          updateKind<Network>(setNetworks);
          scheduleOverviewRefresh();
          break;
        case 'Volume':
          updateKind<Volume>(setVolumes);
          scheduleOverviewRefresh();
          break;
        case 'Job':
          updateKind<Job>(setJobs);
          scheduleOverviewRefresh();
          break;
        case 'Artifact':
          updateKind<Artifact>(setArtifacts);
          scheduleOverviewRefresh();
          break;
        case 'Migration':
          updateKind<Migration>(setMigrations);
          scheduleOverviewRefresh();
          break;
        case 'IngressRoute':
          updateKind<IngressRoute>(setIngressRoutes);
          break;
        case 'PortForward':
          updateKind<PortForward>(setPortForwards);
          break;
        default:
          break;
      }

      setLastUpdated(new Date());
    },
    [scheduleOverviewRefresh],
  );

  useEffect(() => {
    if (!enabled) {
      setLoading(false);
      setWsConnected(false);
      return;
    }

    void refresh(false);
    const interval = window.setInterval(() => {
      void refresh(true);
    }, POLL_INTERVAL_MS);

    return () => {
      window.clearInterval(interval);
      if (refreshTimerRef.current !== null) {
        window.clearTimeout(refreshTimerRef.current);
        refreshTimerRef.current = null;
      }
    };
  }, [enabled, refresh]);

  useEffect(() => {
    if (!enabled) return;

    let disposed = false;
    let ws: WebSocket | null = null;
    let reconnectTimer: number | null = null;
    let attempt = 0;

    const connect = () => {
      if (disposed) return;
      try {
        ws = openWatchWebSocket({ since_rv: rvRef.current || undefined });
      } catch {
        setWsConnected(false);
        return;
      }

      ws.onopen = () => {
        if (disposed) return;
        attempt = 0;
        setWsConnected(true);
      };

      ws.onmessage = (event) => {
        if (disposed || typeof event.data !== 'string') return;
        try {
          const frame = JSON.parse(event.data) as WatchFrame;
          applyWatchFrame(frame);
        } catch {
          // ignore malformed watch frame
        }
      };

      ws.onerror = () => {
        if (disposed) return;
        setWsConnected(false);
      };

      ws.onclose = () => {
        if (disposed) return;
        setWsConnected(false);
        attempt += 1;
        const delay = Math.min(10_000, 1000 * Math.pow(1.5, Math.min(attempt, 6)));
        reconnectTimer = window.setTimeout(connect, delay);
      };
    };

    connect();

    return () => {
      disposed = true;
      setWsConnected(false);
      if (reconnectTimer !== null) window.clearTimeout(reconnectTimer);
      if (ws) {
        ws.onopen = null;
        ws.onmessage = null;
        ws.onerror = null;
        ws.onclose = null;
        try {
          ws.close();
        } catch {
          // ignore
        }
      }
    };
  }, [enabled, applyWatchFrame]);

  return {
    overview,
    nodes,
    sandboxes,
    networks,
    volumes,
    jobs,
    artifacts,
    migrations,
    ingressRoutes,
    portForwards,
    loading,
    error,
    wsConnected,
    resourceVersion,
    lastUpdated,
    refresh,
  };
}
