export * from './types.generated';

import type {
  APIKey,
  ArtifactSpec,
  IngressRouteSpec,
  JobSpec,
  MigrationSpec,
  NetworkSpec,
  NodeSpec,
  NodeToken,
  ObjectKind,
  PortForwardSpec,
  ResourceVector,
  SandboxSpec,
  TenantSpec,
  User,
  VolumeSpec,
  WatchEventType,
} from './types.generated';

// Additional request/response contracts from pkg/api/types.go not emitted by typegen.

export interface ActionResponse {
  ok: boolean;
  action: string;
  resource_id?: string;
  resource_version?: number;
  message?: string;
}

export interface WatchFrame {
  type: WatchEventType;
  kind: ObjectKind;
  resource_version: number;
  object?: unknown;
  object_id?: string;
  tenant_id?: string;
  node_id?: string;
}

export interface ClusterOverview {
  nodes_total: number;
  nodes_ready: number;
  sandboxes_total: number;
  sandboxes_running: number;
  jobs_active: number;
  networks_total: number;
  volumes_total: number;
  artifacts_total: number;
  migrations_active: number;
  capacity: ResourceVector;
  allocatable: ResourceVector;
  allocated: ResourceVector;
  actual_usage: ResourceVector;
  resource_version: number;
}

export interface HealthStatus {
  status: string;
  timestamp?: string;
}

export interface ReadyStatus {
  status: string;
  resource_version?: number;
  ready?: boolean;
  timestamp?: string;
}

export interface DaemonVersionInfo {
  name?: string;
  component?: string;
  version: string;
  git_commit?: string;
  commit?: string;
  build_date?: string;
  go_version?: string;
  platform?: string;
  api_version?: string;
}

export interface AuditEventList {
  items: import('./types.generated').AuditEvent[];
  resource_version: number;
  total: number;
}

// --- Sandbox Requests ---

export interface CreateSandboxRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: SandboxSpec;
}

export interface UpdateSandboxRequest {
  name?: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec?: SandboxSpec;
  resource_version?: number;
}

export interface ExecRequest {
  command: string[];
  env?: Record<string, string>;
  work_dir?: string;
  user?: string;
  stdin?: string;
  timeout_sec?: number;
  tty?: boolean;
  rows?: number;
  cols?: number;
}

export interface ExecResponse {
  exit_code: number;
  stdout?: string;
  stderr?: string;
  timed_out?: boolean;
  duration_ms?: number;
}

export interface ConsoleResizeMessage {
  rows: number;
  cols: number;
}

// --- Job Requests ---

export interface CreateJobRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: JobSpec;
}

// --- Network Requests ---

export interface CreateNetworkRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: NetworkSpec;
}

// --- Volume Requests ---

export interface CreateVolumeRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: VolumeSpec;
}

export interface ResizeVolumeRequest {
  size_mb: number;
  resource_version?: number;
}

export interface CreateVolumeSnapshotRequest {
  name: string;
  volume_id: string;
  description?: string;
  labels?: Record<string, string>;
}

export interface AttachVolumeRequest {
  volume_id: string;
  sandbox_id: string;
  mount_path: string;
  read_only?: boolean;
}

// --- Artifact Requests ---

export interface CreateArtifactRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: ArtifactSpec;
}

// --- Migration Requests ---

export interface CreateMigrationRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: MigrationSpec;
}

// --- Ingress & PortForward Requests ---

export interface CreateIngressRouteRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: IngressRouteSpec;
}

export interface CreatePortForwardRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: PortForwardSpec;
}

// --- Node & Enrollment Requests ---

export interface UpdateNodeRequest {
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec?: NodeSpec;
  resource_version?: number;
}

export interface CreateNodeTokenRequest {
  name: string;
  pool_id?: string;
  node_labels?: Record<string, string>;
  single_use?: boolean;
  ttl_seconds?: number;
}

export interface CreateNodeTokenResponse {
  token: NodeToken;
  secret: string;
}

// --- Auth / Tenant / User / APIKey Requests ---

export interface CreateTenantRequest {
  name: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  spec: TenantSpec;
}

export interface CreateUserRequest {
  name: string;
  email: string;
  username: string;
  password: string;
  role: string;
  tenant_id?: string;
  labels?: Record<string, string>;
}

export interface LoginRequest {
  username: string;
  password: string;
}

export interface LoginResponse {
  token: string;
  expires_at: string;
  user: User;
}

export interface CreateAPIKeyRequest {
  name: string;
  scopes?: string[];
  ttl_seconds?: number;
  labels?: Record<string, string>;
}

export interface CreateAPIKeyResponse {
  api_key: APIKey;
  secret: string;
}
