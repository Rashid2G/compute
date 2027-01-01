export type RuntimeKind = 'firecracker' | 'qemu' | 'podman' | string;

export interface ResourceVector {
  milli_vcpu: number;
  memory_mb: number;
  disk_mb: number;
  iops?: number;
  net_mbps?: number;
  gpus?: number;
}

export interface SandboxNetworkRef {
  network_id: string;
  static_ip?: string;
  expose_ports?: Array<{
    name?: string;
    container_port: number;
    host_port?: number;
    protocol?: string;
  }>;
}

export interface SandboxCreateOptions {
  template?: string;
  image?: string;
  imageRef?: string;
  runtime?: RuntimeKind;
  tier?: '1vcpu' | '2vcpu' | '4vcpu' | string;
  vcpus?: number;
  milliVcpu?: number;
  memoryMb?: number;
  diskMb?: number;
  name?: string;
  labels?: Record<string, string>;
  annotations?: Record<string, string>;
  networks?: SandboxNetworkRef[];
  apiKey?: string;
  host?: string;
  timeout?: number;
  startupScript?: string;
  pollIntervalMs?: number;
}

export interface ExecOptions {
  timeout?: number;
  user?: string;
  env?: Record<string, string>;
  cwd?: string;
  stdin?: string | Uint8Array;
}

export interface ExecutionResult {
  stdout: string;
  stderr: string;
  exitCode: number;
  durationMs: number;
  timedOut?: boolean;
}

export interface FileEntry {
  name: string;
  path: string;
  isDir: boolean;
  size: number;
}

export interface ProcessInfo {
  pid: number;
  ppid: number;
  user: string;
  cpu: number;
  memory: number;
  status: string;
  command: string;
  args: string;
}

export interface PortForwardOptions {
  listenPort?: number;
  protocol?: 'tcp' | 'udp' | string;
  public?: boolean;
  name?: string;
}

export interface IngressOptions {
  pathPrefix?: string;
  tls?: boolean;
  public?: boolean;
  name?: string;
  authMode?: string;
}
