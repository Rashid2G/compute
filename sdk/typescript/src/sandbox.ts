import {
  ExecOptions,
  ExecutionResult,
  FileEntry,
  IngressOptions,
  PortForwardOptions,
  ProcessInfo,
  ResourceVector,
  SandboxCreateOptions,
} from './types';

const DEFAULT_HOST = 'http://127.0.0.1:8080';
const SIGNAL_RE = /^[A-Za-z0-9]+$/;

function resolveHost(host?: string): string {
  const raw = (
    host ||
    (typeof process !== 'undefined'
      ? process.env.COMPUTE_API_URL || process.env.COMPUTE_HOST || process.env.COMPUTE_DAEMON
      : '') ||
    DEFAULT_HOST
  ).trim();
  const normalized = raw.startsWith('http://') || raw.startsWith('https://') ? raw : `http://${raw}`;
  return normalized.replace(/\/+$/, '');
}

function resolveApiKey(apiKey?: string): string | undefined {
  return (
    (
      apiKey ||
      (typeof process !== 'undefined'
        ? process.env.COMPUTE_API_TOKEN || process.env.COMPUTE_API_KEY
        : undefined) ||
      ''
    ).trim() || undefined
  );
}

function shellQuote(value: string): string {
  return `'${value.replace(/'/g, `'\\''`)}'`;
}

function encodeBase64(input: string | Uint8Array): string {
  if (typeof Buffer !== 'undefined') {
    const buf = typeof input === 'string' ? Buffer.from(input, 'utf-8') : Buffer.from(input);
    return buf.toString('base64');
  }
  const bytes = typeof input === 'string' ? new TextEncoder().encode(input) : input;
  let binary = '';
  for (let i = 0; i < bytes.length; i += 1) {
    binary += String.fromCharCode(bytes[i]);
  }
  return btoa(binary);
}

function decodeBase64ToText(value?: string): string {
  if (!value) return '';
  if (typeof Buffer !== 'undefined') {
    return Buffer.from(value, 'base64').toString('utf-8');
  }
  const binary = atob(value);
  const bytes = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i += 1) {
    bytes[i] = binary.charCodeAt(i);
  }
  return new TextDecoder().decode(bytes);
}

function tierResources(tier?: string): ResourceVector {
  if (tier === '2vcpu') {
    return { milli_vcpu: 2000, memory_mb: 2048, disk_mb: 8192 };
  }
  if (tier === '4vcpu') {
    return { milli_vcpu: 4000, memory_mb: 4096, disk_mb: 16384 };
  }
  return { milli_vcpu: 1000, memory_mb: 512, disk_mb: 4096 };
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

export class Commands {
  constructor(private readonly sandbox: Sandbox) {}

  async run(command: string | string[], options?: ExecOptions): Promise<ExecutionResult> {
    const cmdArray = Array.isArray(command) ? command.map(String) : ['/bin/sh', '-c', command];
    const timeoutSec = options?.timeout && options.timeout > 0 ? options.timeout : 60;
    const payload: Record<string, unknown> = {
      command: cmdArray,
      timeout_sec: timeoutSec,
    };
    if (options?.user) payload.user = options.user;
    if (options?.env) payload.env = options.env;
    if (options?.cwd) payload.work_dir = options.cwd;
    if (options?.stdin !== undefined) {
      payload.stdin = encodeBase64(options.stdin);
    }

    const res = await this.sandbox.request(
      'POST',
      `/api/v1/sandboxes/${this.sandbox.id}/exec`,
      payload,
      timeoutSec + 15
    );
    const data = await res.json();
    return {
      stdout: decodeBase64ToText(data.stdout),
      stderr: decodeBase64ToText(data.stderr),
      exitCode: data.exit_code ?? 0,
      durationMs: data.duration_ms ?? 0,
      timedOut: Boolean(data.timed_out),
    };
  }
}

export class Filesystem {
  constructor(private readonly sandbox: Sandbox) {}

  async write(path: string, content: string, format: 'text' | 'base64' = 'text'): Promise<void> {
    const b64 = format === 'base64' ? content.replace(/\s+/g, '') : encodeBase64(content);
    const qpath = shellQuote(path);
    const script = `mkdir -p -- "$(dirname -- ${qpath})" && base64 -d > ${qpath}`;
    const res = await this.sandbox.commands.run(script, { stdin: b64 });
    if (res.timedOut || res.exitCode !== 0) {
      throw new Error(
        res.timedOut
          ? `Timed out writing ${path}: ${res.stderr}`
          : `Failed to write ${path} (exit ${res.exitCode}): ${res.stderr}`
      );
    }
  }

  async read(path: string, format: 'text' | 'base64' = 'text'): Promise<string> {
    const qpath = shellQuote(path);
    const res = await this.sandbox.commands.run(`base64 < ${qpath}`);
    if (res.timedOut || res.exitCode !== 0) {
      throw new Error(
        res.timedOut
          ? `Timed out reading ${path}: ${res.stderr}`
          : `Failed to read ${path} (exit ${res.exitCode}): ${res.stderr}`
      );
    }
    const compact = res.stdout.replace(/\s+/g, '');
    return format === 'base64' ? compact : decodeBase64ToText(compact);
  }

  async list(path: string = '/workspace'): Promise<FileEntry[]> {
    const qpath = shellQuote(path);
    const script = [
      `d=${qpath};`,
      'if [ ! -d "$d" ]; then echo "not a directory" >&2; exit 1; fi;',
      'for f in "$d"/* "$d"/.*; do',
      'name=${f##*/};',
      'if [ "$name" = "." ] || [ "$name" = ".." ]; then continue; fi;',
      '[ -e "$f" ] || [ -L "$f" ] || continue;',
      'if [ -d "$f" ]; then is_dir=1; size=0;',
      'else is_dir=0; size=$(wc -c < "$f" 2>/dev/null | tr -d " " || echo 0); fi;',
      'printf "%s\\t%s\\t%s\\n" "$is_dir" "$size" "$name";',
      'done',
    ].join(' ');

    const res = await this.sandbox.commands.run(script);
    if (res.timedOut || res.exitCode !== 0) {
      throw new Error(
        res.timedOut
          ? `Timed out listing ${path}: ${res.stderr}`
          : `Failed to list ${path} (exit ${res.exitCode}): ${res.stderr}`
      );
    }

    const base = path.replace(/\/+$/, '') || '/';
    const entries: FileEntry[] = [];
    for (const line of res.stdout.split(/\r?\n/)) {
      if (!line) continue;
      const firstTab = line.indexOf('\t');
      const secondTab = firstTab >= 0 ? line.indexOf('\t', firstTab + 1) : -1;
      if (firstTab < 0 || secondTab < 0) continue;
      const isDirStr = line.slice(0, firstTab);
      const sizeStr = line.slice(firstTab + 1, secondTab);
      const name = line.slice(secondTab + 1);
      entries.push({
        name,
        path: base === '/' ? `/${name}` : `${base}/${name}`,
        isDir: isDirStr === '1',
        size: /^\d+$/.test(sizeStr) ? parseInt(sizeStr, 10) : 0,
      });
    }
    return entries;
  }

  async remove(path: string): Promise<void> {
    const res = await this.sandbox.commands.run(`rm -rf -- ${shellQuote(path)}`);
    if (res.timedOut || res.exitCode !== 0) {
      throw new Error(
        res.timedOut
          ? `Timed out removing ${path}: ${res.stderr}`
          : `Failed to remove ${path} (exit ${res.exitCode}): ${res.stderr}`
      );
    }
  }

  async mkdir(path: string): Promise<void> {
    const res = await this.sandbox.commands.run(`mkdir -p -- ${shellQuote(path)}`);
    if (res.timedOut || res.exitCode !== 0) {
      throw new Error(
        res.timedOut
          ? `Timed out creating directory ${path}: ${res.stderr}`
          : `Failed to mkdir ${path} (exit ${res.exitCode}): ${res.stderr}`
      );
    }
  }
}

export class ProcessManager {
  constructor(private readonly sandbox: Sandbox) {}

  async list(): Promise<ProcessInfo[]> {
    const script =
      'ps -eo pid=,ppid=,user=,pcpu=,pmem=,stat=,comm=,args= 2>/dev/null || ps -o pid,ppid,user,stat,args';
    const res = await this.sandbox.commands.run(script);
    const processes: ProcessInfo[] = [];

    for (const line of res.stdout.split(/\r?\n/)) {
      const trimmed = line.trim();
      if (!trimmed) continue;
      const match8 = trimmed.match(/^(\d+)\s+(\d+)\s+(\S+)\s+([\d.]+)\s+([\d.]+)\s+(\S+)\s+(\S+)\s+(.*)$/);
      if (match8) {
        processes.push({
          pid: parseInt(match8[1], 10),
          ppid: parseInt(match8[2], 10),
          user: match8[3],
          cpu: parseFloat(match8[4]),
          memory: parseFloat(match8[5]),
          status: match8[6],
          command: match8[7],
          args: match8[8],
        });
        continue;
      }
      const match5 = trimmed.match(/^(\d+)\s+(\d+)\s+(\S+)\s+(\S+)\s+(.*)$/);
      if (match5) {
        const args = match5[5];
        processes.push({
          pid: parseInt(match5[1], 10),
          ppid: parseInt(match5[2], 10),
          user: match5[3],
          cpu: 0,
          memory: 0,
          status: match5[4],
          command: args.split(/\s+/, 1)[0] || '',
          args,
        });
      }
    }
    return processes;
  }

  async start(command: string, options?: { cwd?: string; env?: Record<string, string> }): Promise<number> {
    const script = `nohup /bin/sh -c ${shellQuote(command)} >/dev/null 2>&1 </dev/null & echo $!`;
    const res = await this.sandbox.commands.run(script, {
      cwd: options?.cwd,
      env: options?.env,
    });
    if (res.timedOut || res.exitCode !== 0) {
      throw new Error(
        res.timedOut
          ? `Timed out starting process: ${res.stderr}`
          : `Failed to start process (exit ${res.exitCode}): ${res.stderr}`
      );
    }
    const lines = res.stdout.trim().split(/\r?\n/);
    const last = lines[lines.length - 1] || '0';
    return /^\d+$/.test(last) ? parseInt(last, 10) : 0;
  }

  async kill(pid: number, signal: string = 'SIGTERM'): Promise<void> {
    const sig = signal.trim();
    if (!SIGNAL_RE.test(sig)) {
      throw new Error(`Invalid signal: ${signal}`);
    }
    const res = await this.sandbox.commands.run(`kill -s ${sig} ${Math.trunc(pid)}`);
    if (res.timedOut || res.exitCode !== 0) {
      throw new Error(
        res.timedOut
          ? `Timed out killing process ${pid}: ${res.stderr}`
          : `Failed to kill process ${pid} (exit ${res.exitCode}): ${res.stderr}`
      );
    }
  }
}

export class Sandbox {
  public readonly id: string;
  public readonly commands: Commands;
  public readonly files: Filesystem;
  public readonly process: ProcessManager;

  private readonly host: string;
  private readonly apiKey?: string;
  private readonly timeout?: number;

  constructor(id: string, host: string, apiKey?: string, timeout?: number) {
    this.id = id;
    this.host = host.replace(/\/+$/, '');
    this.apiKey = apiKey;
    this.timeout = timeout;
    this.commands = new Commands(this);
    this.files = new Filesystem(this);
    this.process = new ProcessManager(this);
  }

  static async create(options: SandboxCreateOptions = {}): Promise<Sandbox> {
    const normalizedHost = resolveHost(options.host);
    const apiKey = resolveApiKey(options.apiKey);
    const timeoutSec = options.timeout && options.timeout > 0 ? options.timeout : 120;
    const pollIntervalMs = options.pollIntervalMs && options.pollIntervalMs > 0 ? options.pollIntervalMs : 500;

    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (apiKey) {
      headers['Authorization'] = `Bearer ${apiKey}`;
      headers['X-API-Key'] = apiKey;
    }

    const baseRes = tierResources(options.tier);
    const resources: ResourceVector = {
      milli_vcpu:
        options.milliVcpu !== undefined
          ? options.milliVcpu
          : options.vcpus !== undefined
            ? options.vcpus * 1000
            : baseRes.milli_vcpu,
      memory_mb: options.memoryMb !== undefined ? options.memoryMb : baseRes.memory_mb,
      disk_mb: options.diskMb !== undefined ? options.diskMb : baseRes.disk_mb,
    };

    const spec: Record<string, unknown> = {
      desired_state: 'Running',
      runtime: options.runtime || 'firecracker',
      image_ref: options.imageRef || options.image || options.template || '',
      resources: {
        requests: resources,
        limits: { ...resources },
      },
    };
    if (options.networks) spec.networks = options.networks;
    if (options.startupScript) spec.startup_script = options.startupScript;

    const body: Record<string, unknown> = {
      name: (options.name || `sb-${Date.now()}`).trim(),
      spec,
    };
    if (options.labels) body.labels = options.labels;
    if (options.annotations) body.annotations = options.annotations;

    const createSignal =
      typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function'
        ? AbortSignal.timeout(timeoutSec * 1000)
        : undefined;

    const createRes = await fetch(`${normalizedHost}/api/v1/sandboxes`, {
      method: 'POST',
      headers,
      signal: createSignal,
      body: JSON.stringify(body),
    });

    if (!createRes.ok) {
      const errText = await createRes.text();
      throw new Error(`Failed to create sandbox (${createRes.status}): ${errText}`);
    }

    let data = await createRes.json();
    const sandboxId: string | undefined = data?.id;
    if (!sandboxId) {
      throw new Error(`Create sandbox response missing id: ${JSON.stringify(data)}`);
    }

    const deadline = Date.now() + timeoutSec * 1000;
    try {
      while (true) {
        const phase: string = data?.status?.phase || '';
        if (phase === 'Running') {
          break;
        }
        if (phase === 'Failed') {
          const reason = data?.status?.message || data?.status?.reason || 'unknown error';
          throw new Error(`Sandbox ${sandboxId} failed to start: ${reason}`);
        }
        if (Date.now() >= deadline) {
          throw new Error(
            `Timed out waiting for sandbox ${sandboxId} to reach Running phase (last phase: ${phase || 'Pending'})`
          );
        }
        await sleep(pollIntervalMs);
        const remainingMs = Math.max(1000, deadline - Date.now());
        const pollSignal =
          typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function'
            ? AbortSignal.timeout(Math.min(15000, remainingMs))
            : undefined;
        const pollRes = await fetch(`${normalizedHost}/api/v1/sandboxes/${sandboxId}`, {
          method: 'GET',
          headers,
          signal: pollSignal,
        });
        if (!pollRes.ok) {
          const errText = await pollRes.text();
          throw new Error(`Failed polling sandbox ${sandboxId} (${pollRes.status}): ${errText}`);
        }
        data = await pollRes.json();
      }
    } catch (err) {
      try {
        await fetch(`${normalizedHost}/api/v1/sandboxes/${sandboxId}`, {
          method: 'DELETE',
          headers,
        });
      } catch {
        // Best-effort cleanup
      }
      throw err;
    }

    return new Sandbox(sandboxId, normalizedHost, apiKey, options.timeout);
  }

  static connect(id: string, options: { host?: string; apiKey?: string; timeout?: number } = {}): Sandbox {
    return new Sandbox(id, resolveHost(options.host), resolveApiKey(options.apiKey), options.timeout);
  }

  async status(): Promise<any> {
    const res = await this.request('GET', `/api/v1/sandboxes/${this.id}`);
    return res.json();
  }

  async start(): Promise<any> {
    const res = await this.request('POST', `/api/v1/sandboxes/${this.id}/start`);
    return res.json();
  }

  async stop(): Promise<any> {
    const res = await this.request('POST', `/api/v1/sandboxes/${this.id}/stop`);
    return res.json();
  }

  async pause(): Promise<any> {
    const res = await this.request('POST', `/api/v1/sandboxes/${this.id}/pause`);
    return res.json();
  }

  async resume(): Promise<any> {
    const res = await this.request('POST', `/api/v1/sandboxes/${this.id}/resume`);
    return res.json();
  }

  async hibernate(): Promise<any> {
    const res = await this.request('POST', `/api/v1/sandboxes/${this.id}/hibernate`);
    return res.json();
  }

  /**
   * Create a declarative L4 PortForward targeting a sandbox port.
   */
  async exposePort(port: number, options: PortForwardOptions = {}): Promise<any> {
    const targetPort = Math.trunc(port);
    const listenPort = options.listenPort !== undefined ? Math.trunc(options.listenPort) : targetPort;
    const payload = {
      name: options.name || `pf-${this.id}-${targetPort}`,
      spec: {
        sandbox_id: this.id,
        protocol: options.protocol || 'tcp',
        listen_port: listenPort,
        target_port: targetPort,
        public: options.public ?? true,
      },
    };
    const res = await this.request('POST', '/api/v1/port-forwards', payload);
    return res.json();
  }

  /**
   * Create a declarative L7 IngressRoute targeting a sandbox port.
   */
  async createIngress(hostname: string, targetPort: number, options: IngressOptions = {}): Promise<any> {
    const spec: Record<string, unknown> = {
      sandbox_id: this.id,
      hostname,
      path_prefix: options.pathPrefix || '/',
      target_port: Math.trunc(targetPort),
      tls: options.tls ?? false,
      public: options.public ?? true,
    };
    if (options.authMode) spec.auth_mode = options.authMode;
    const payload = {
      name: options.name || `ing-${this.id}-${Math.trunc(targetPort)}`,
      spec,
    };
    const res = await this.request('POST', '/api/v1/ingress', payload);
    return res.json();
  }

  async kill(): Promise<void> {
    await this.request('DELETE', `/api/v1/sandboxes/${this.id}`);
  }

  async request(method: string, path: string, body?: any, timeoutSec?: number): Promise<Response> {
    const headers: Record<string, string> = {};
    if (this.apiKey) {
      headers['Authorization'] = `Bearer ${this.apiKey}`;
      headers['X-API-Key'] = this.apiKey;
    }
    if (body !== undefined) {
      headers['Content-Type'] = 'application/json';
    }

    const effectiveTimeout = timeoutSec !== undefined ? timeoutSec : this.timeout;
    const signal =
      effectiveTimeout &&
      effectiveTimeout > 0 &&
      typeof AbortSignal !== 'undefined' &&
      typeof AbortSignal.timeout === 'function'
        ? AbortSignal.timeout(effectiveTimeout * 1000)
        : undefined;

    const res = await fetch(`${this.host}${path}`, {
      method,
      headers,
      signal,
      body: body !== undefined ? JSON.stringify(body) : undefined,
    });

    if (!res.ok) {
      const err = await res.text();
      throw new Error(`Compute API Error (${res.status}): ${err}`);
    }

    return res;
  }
}
