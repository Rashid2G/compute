import type {
  APIError,
  APIKeyList,
  ActionResponse,
  Artifact,
  ArtifactList,
  AttachVolumeRequest,
  AuditEventList,
  BulkCreateSandboxesRequest,
  BulkCreateSandboxesResponse,
  BulkSandboxActionRequest,
  BulkSandboxActionResponse,
  ClusterOverview,
  CreateAPIKeyRequest,
  CreateAPIKeyResponse,
  CreateArtifactRequest,
  CreateIngressRouteRequest,
  CreateJobRequest,
  CreateMigrationRequest,
  CreateNetworkRequest,
  CreateNodeTokenRequest,
  CreateNodeTokenResponse,
  CreatePortForwardRequest,
  CreateSandboxRequest,
  CreateVolumeRequest,
  CreateVolumeSnapshotRequest,
  DaemonVersionInfo,
  ExecRequest,
  ExecResponse,
  HealthStatus,
  IngressRoute,
  IngressRouteList,
  Job,
  JobList,
  LoginRequest,
  LoginResponse,
  Migration,
  MigrationList,
  Network,
  NetworkEndpointList,
  NetworkList,
  Node,
  NodeList,
  NodeTokenList,
  ObjectKind,
  PortForward,
  PortForwardList,
  ReadyStatus,
  ResizeVolumeRequest,
  Sandbox,
  SandboxList,
  UpdateNodeRequest,
  UpdateSandboxRequest,
  User,
  Volume,
  VolumeAttachment,
  VolumeList,
  VolumeSnapshot,
  VolumeSnapshotList,
} from './types';

export const TOKEN_STORAGE_KEY = 'compute_token';

type UnauthorizedListener = () => void;
const unauthorizedListeners = new Set<UnauthorizedListener>();

export function onUnauthorized(listener: UnauthorizedListener): () => void {
  unauthorizedListeners.add(listener);
  return () => {
    unauthorizedListeners.delete(listener);
  };
}

function emitUnauthorized(): void {
  for (const listener of unauthorizedListeners) {
    listener();
  }
}

export function getStoredToken(): string | null {
  try {
    return window.localStorage.getItem(TOKEN_STORAGE_KEY);
  } catch {
    return null;
  }
}

export function setStoredToken(token: string): void {
  try {
    window.localStorage.setItem(TOKEN_STORAGE_KEY, token);
  } catch {
    // ignore storage errors
  }
}

export function clearStoredToken(): void {
  try {
    window.localStorage.removeItem(TOKEN_STORAGE_KEY);
  } catch {
    // ignore storage errors
  }
}

export class APIRequestError extends Error {
  status: number;
  code?: string;
  details?: Record<string, unknown>;
  traceId?: string;

  constructor(
    message: string,
    status: number,
    options?: {
      code?: string;
      details?: Record<string, unknown>;
      traceId?: string;
    },
  ) {
    super(message);
    this.name = 'APIRequestError';
    this.status = status;
    this.code = options?.code;
    this.details = options?.details;
    this.traceId = options?.traceId;
  }
}

export function errorMessage(err: unknown): string {
  if (err instanceof APIRequestError) return err.message;
  if (err instanceof Error) return err.message;
  return String(err);
}

interface RequestOptions extends RequestInit {
  skipAuth?: boolean;
  skipUnauthorizedEvent?: boolean;
}

async function request<T>(
  path: string,
  options: RequestOptions = {},
): Promise<T> {
  const { skipAuth, skipUnauthorizedEvent, headers, ...rest } = options;
  const reqHeaders = new Headers(headers);

  if (rest.body !== undefined && !reqHeaders.has('Content-Type')) {
    reqHeaders.set('Content-Type', 'application/json');
  }
  if (!skipAuth) {
    const token = getStoredToken();
    if (token && !reqHeaders.has('Authorization')) {
      reqHeaders.set('Authorization', `Bearer ${token}`);
    }
  }

  const res = await fetch(path, {
    ...rest,
    headers: reqHeaders,
  });

  if (res.status === 401 && !skipUnauthorizedEvent) {
    emitUnauthorized();
  }

  const contentType = res.headers.get('Content-Type') ?? '';
  const isJSON = contentType.includes('application/json');
  const body = isJSON ? await res.json().catch(() => null) : await res.text().catch(() => '');

  if (!res.ok) {
    const apiErr = (body && typeof body === 'object' ? body : null) as
      | Partial<APIError>
      | null;
    const message =
      apiErr?.message ||
      (typeof body === 'string' && body.trim() ? body.trim() : '') ||
      `Request failed (${res.status})`;
    throw new APIRequestError(message, res.status, {
      code: apiErr?.code,
      details: apiErr?.details,
      traceId: apiErr?.trace_id,
    });
  }

  return body as T;
}

function enc(id: string): string {
  return encodeURIComponent(id);
}

function jsonBody(payload: unknown): string {
  return JSON.stringify(payload);
}

export function buildWebSocketURL(
  path: string,
  params?: Record<string, string | number | undefined>,
): string {
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  const url = new URL(path, `${proto}//${window.location.host}`);
  const token = getStoredToken();
  if (token && !params?.token) {
    url.searchParams.set('token', token);
  }
  if (params) {
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== '') {
        url.searchParams.set(k, String(v));
      }
    }
  }
  return url.toString();
}

export interface WatchOptions {
  kind?: ObjectKind;
  node_id?: string;
  object_id?: string;
  tenant_id?: string;
  since_rv?: number;
}

export function watchWebSocketURL(options: WatchOptions = {}): string {
  return buildWebSocketURL('/api/v1/watch', {
    kind: options.kind,
    node_id: options.node_id,
    object_id: options.object_id,
    tenant_id: options.tenant_id,
    since_rv:
      options.since_rv !== undefined && options.since_rv > 0
        ? options.since_rv
        : undefined,
  });
}

export function openWatchWebSocket(options: WatchOptions = {}): WebSocket {
  return new WebSocket(watchWebSocketURL(options));
}

export interface ConsoleOptions {
  user?: string;
  rows?: number;
  cols?: number;
}

export function consoleWebSocketURL(
  sandboxId: string,
  options: ConsoleOptions = {},
): string {
  return buildWebSocketURL(`/api/v1/sandboxes/${enc(sandboxId)}/console`, {
    user: options.user,
    rows: options.rows,
    cols: options.cols,
  });
}

export function openConsoleWebSocket(
  sandboxId: string,
  options: ConsoleOptions = {},
): WebSocket {
  return new WebSocket(consoleWebSocketURL(sandboxId, options));
}

export const api = {
  clearAuth: clearStoredToken,
  setToken: setStoredToken,
  getToken: getStoredToken,

  // --- Auth & System ---
  async login(payload: LoginRequest): Promise<LoginResponse> {
    const res = await request<LoginResponse>('/api/v1/auth/login', {
      method: 'POST',
      body: jsonBody(payload),
      skipAuth: true,
      skipUnauthorizedEvent: true,
    });
    if (res.token) {
      setStoredToken(res.token);
    }
    return res;
  },
  me(): Promise<User> {
    return request<User>('/api/v1/auth/me');
  },
  overview(): Promise<ClusterOverview> {
    return request<ClusterOverview>('/api/v1/overview');
  },
  health(): Promise<HealthStatus> {
    return request<HealthStatus>('/api/v1/health', { skipAuth: true });
  },
  ready(): Promise<ReadyStatus> {
    return request<ReadyStatus>('/api/v1/ready', { skipAuth: true });
  },
  version(): Promise<DaemonVersionInfo> {
    return request<DaemonVersionInfo>('/api/v1/version', { skipAuth: true });
  },

  // --- Nodes & Join Tokens ---
  listNodes(): Promise<NodeList> {
    return request<NodeList>('/api/v1/nodes');
  },
  updateNode(id: string, payload: UpdateNodeRequest): Promise<Node> {
    return request<Node>(`/api/v1/nodes/${enc(id)}`, {
      method: 'PATCH',
      body: jsonBody(payload),
    });
  },
  deleteNode(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/nodes/${enc(id)}`, {
      method: 'DELETE',
    });
  },
  createNodeToken(
    payload: CreateNodeTokenRequest,
  ): Promise<CreateNodeTokenResponse> {
    return request<CreateNodeTokenResponse>('/api/v1/node-tokens', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  listNodeTokens(): Promise<NodeTokenList> {
    return request<NodeTokenList>('/api/v1/node-tokens');
  },
  deleteNodeToken(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/node-tokens/${enc(id)}`, {
      method: 'DELETE',
    });
  },

  // --- Sandboxes ---
  listSandboxes(): Promise<SandboxList> {
    return request<SandboxList>('/api/v1/sandboxes');
  },
  createSandbox(payload: CreateSandboxRequest): Promise<Sandbox> {
    return request<Sandbox>('/api/v1/sandboxes', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  bulkCreateSandboxes(
    payload: BulkCreateSandboxesRequest,
  ): Promise<BulkCreateSandboxesResponse> {
    return request<BulkCreateSandboxesResponse>('/api/v1/sandboxes/bulk', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  bulkSandboxAction(
    payload: BulkSandboxActionRequest,
  ): Promise<BulkSandboxActionResponse> {
    return request<BulkSandboxActionResponse>('/api/v1/sandboxes/bulk-action', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  getSandbox(id: string): Promise<Sandbox> {
    return request<Sandbox>(`/api/v1/sandboxes/${enc(id)}`);
  },
  updateSandbox(id: string, payload: UpdateSandboxRequest): Promise<Sandbox> {
    return request<Sandbox>(`/api/v1/sandboxes/${enc(id)}`, {
      method: 'PATCH',
      body: jsonBody(payload),
    });
  },
  deleteSandbox(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/sandboxes/${enc(id)}`, {
      method: 'DELETE',
    });
  },
  startSandbox(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/sandboxes/${enc(id)}/start`, {
      method: 'POST',
    });
  },
  stopSandbox(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/sandboxes/${enc(id)}/stop`, {
      method: 'POST',
    });
  },
  pauseSandbox(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/sandboxes/${enc(id)}/pause`, {
      method: 'POST',
    });
  },
  resumeSandbox(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/sandboxes/${enc(id)}/resume`, {
      method: 'POST',
    });
  },
  hibernateSandbox(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/sandboxes/${enc(id)}/hibernate`, {
      method: 'POST',
    });
  },
  execSandbox(id: string, payload: ExecRequest): Promise<ExecResponse> {
    return request<ExecResponse>(`/api/v1/sandboxes/${enc(id)}/exec`, {
      method: 'POST',
      body: jsonBody(payload),
    });
  },

  // --- Networks ---
  listNetworks(): Promise<NetworkList> {
    return request<NetworkList>('/api/v1/networks');
  },
  createNetwork(payload: CreateNetworkRequest): Promise<Network> {
    return request<Network>('/api/v1/networks', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  deleteNetwork(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/networks/${enc(id)}`, {
      method: 'DELETE',
    });
  },
  listNetworkEndpoints(id: string): Promise<NetworkEndpointList> {
    return request<NetworkEndpointList>(
      `/api/v1/networks/${enc(id)}/endpoints`,
    );
  },

  // --- Volumes ---
  listVolumes(): Promise<VolumeList> {
    return request<VolumeList>('/api/v1/volumes');
  },
  createVolume(payload: CreateVolumeRequest): Promise<Volume> {
    return request<Volume>('/api/v1/volumes', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  resizeVolume(id: string, payload: ResizeVolumeRequest): Promise<Volume> {
    return request<Volume>(`/api/v1/volumes/${enc(id)}/resize`, {
      method: 'PATCH',
      body: jsonBody(payload),
    });
  },
  deleteVolume(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/volumes/${enc(id)}`, {
      method: 'DELETE',
    });
  },
  createVolumeSnapshot(
    id: string,
    payload: Omit<CreateVolumeSnapshotRequest, 'volume_id'>,
  ): Promise<VolumeSnapshot> {
    return request<VolumeSnapshot>(`/api/v1/volumes/${enc(id)}/snapshots`, {
      method: 'POST',
      body: jsonBody({ ...payload, volume_id: id }),
    });
  },
  listVolumeSnapshots(id: string): Promise<VolumeSnapshotList> {
    return request<VolumeSnapshotList>(
      `/api/v1/volumes/${enc(id)}/snapshots`,
    );
  },
  attachVolume(
    id: string,
    payload: Omit<AttachVolumeRequest, 'volume_id'>,
  ): Promise<VolumeAttachment> {
    return request<VolumeAttachment>(`/api/v1/volumes/${enc(id)}/attach`, {
      method: 'POST',
      body: jsonBody({ ...payload, volume_id: id }),
    });
  },
  detachVolume(id: string, sandboxId?: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/volumes/${enc(id)}/detach`, {
      method: 'POST',
      body: jsonBody(sandboxId ? { sandbox_id: sandboxId } : {}),
    });
  },

  // --- Jobs ---
  listJobs(): Promise<JobList> {
    return request<JobList>('/api/v1/jobs');
  },
  createJob(payload: CreateJobRequest): Promise<Job> {
    return request<Job>('/api/v1/jobs', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  deleteJob(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/jobs/${enc(id)}`, {
      method: 'DELETE',
    });
  },

  // --- Artifacts ---
  listArtifacts(): Promise<ArtifactList> {
    return request<ArtifactList>('/api/v1/artifacts');
  },
  createArtifact(payload: CreateArtifactRequest): Promise<Artifact> {
    return request<Artifact>('/api/v1/artifacts', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  deleteArtifact(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/artifacts/${enc(id)}`, {
      method: 'DELETE',
    });
  },

  // --- Migrations ---
  listMigrations(): Promise<MigrationList> {
    return request<MigrationList>('/api/v1/migrations');
  },
  createMigration(payload: CreateMigrationRequest): Promise<Migration> {
    return request<Migration>('/api/v1/migrations', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  deleteMigration(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/migrations/${enc(id)}`, {
      method: 'DELETE',
    });
  },

  // --- Ingress & Port Forwards ---
  listIngressRoutes(): Promise<IngressRouteList> {
    return request<IngressRouteList>('/api/v1/ingress');
  },
  createIngressRoute(
    payload: CreateIngressRouteRequest,
  ): Promise<IngressRoute> {
    return request<IngressRoute>('/api/v1/ingress', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  deleteIngressRoute(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/ingress/${enc(id)}`, {
      method: 'DELETE',
    });
  },
  listPortForwards(): Promise<PortForwardList> {
    return request<PortForwardList>('/api/v1/port-forwards');
  },
  createPortForward(payload: CreatePortForwardRequest): Promise<PortForward> {
    return request<PortForward>('/api/v1/port-forwards', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  deletePortForward(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/port-forwards/${enc(id)}`, {
      method: 'DELETE',
    });
  },

  // --- API Keys & Audit ---
  listAPIKeys(): Promise<APIKeyList> {
    return request<APIKeyList>('/api/v1/api-keys');
  },
  createAPIKey(payload: CreateAPIKeyRequest): Promise<CreateAPIKeyResponse> {
    return request<CreateAPIKeyResponse>('/api/v1/api-keys', {
      method: 'POST',
      body: jsonBody(payload),
    });
  },
  deleteAPIKey(id: string): Promise<ActionResponse> {
    return request<ActionResponse>(`/api/v1/api-keys/${enc(id)}`, {
      method: 'DELETE',
    });
  },
  listAuditEvents(limit = 100): Promise<AuditEventList> {
    return request<AuditEventList>(`/api/v1/audit?limit=${limit}`);
  },
};
