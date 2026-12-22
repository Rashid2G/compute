import { ExecutionResult, FileEntry, NetworkIsolationMode, ProcessInfo, SandboxCreateOptions } from './types';

export class Commands {
  constructor(private readonly sandbox: Sandbox) {}

  async run(command: string, options?: { timeout?: number; user?: string }): Promise<ExecutionResult> {
    const payload = {
      command,
      timeout: options?.timeout ?? 60,
      user: options?.user,
    };
    const res = await this.sandbox.request('POST', `/api/v1/sandboxes/${this.sandbox.id}/exec`, payload);
    const data = await res.json();
    return {
      stdout: data.stdout || '',
      stderr: data.stderr || '',
      exitCode: data.exit_code ?? 0,
      durationMs: data.duration_ms ?? 0,
    };
  }
}

export class Filesystem {
  constructor(private readonly sandbox: Sandbox) {}

  async write(path: string, content: string, format: 'text' | 'base64' = 'text'): Promise<void> {
    await this.sandbox.request('POST', `/api/v1/sandboxes/${this.sandbox.id}/files/write`, {
      path,
      content,
      format,
    });
  }

  async read(path: string, format: 'text' | 'base64' = 'text'): Promise<string> {
    const q = new URLSearchParams({ path, format });
    const res = await this.sandbox.request('GET', `/api/v1/sandboxes/${this.sandbox.id}/files/read?${q.toString()}`);
    const data = await res.json();
    return data.content || '';
  }

  async list(path: string = '/workspace'): Promise<FileEntry[]> {
    const q = new URLSearchParams({ path });
    const res = await this.sandbox.request('GET', `/api/v1/sandboxes/${this.sandbox.id}/files/list?${q.toString()}`);
    const data = await res.json();
    return (data.entries || []).map((e: any) => ({
      name: e.name,
      path: e.path,
      isDir: e.is_dir,
      size: e.size,
    }));
  }

  async remove(path: string): Promise<void> {
    const q = new URLSearchParams({ path });
    await this.sandbox.request('DELETE', `/api/v1/sandboxes/${this.sandbox.id}/files?${q.toString()}`);
  }

  async mkdir(path: string): Promise<void> {
    await this.sandbox.request('POST', `/api/v1/sandboxes/${this.sandbox.id}/files/mkdir`, { path });
  }
}

export class ProcessManager {
  constructor(private readonly sandbox: Sandbox) {}

  async list(): Promise<ProcessInfo[]> {
    const res = await this.sandbox.request('GET', `/api/v1/sandboxes/${this.sandbox.id}/processes`);
    const data = await res.json();
    return data.processes || [];
  }

  async start(command: string, options?: { cwd?: string; env?: Record<string, string> }): Promise<number> {
    const res = await this.sandbox.request('POST', `/api/v1/sandboxes/${this.sandbox.id}/processes`, {
      command,
      cwd: options?.cwd,
      env: options?.env,
    });
    const data = await res.json();
    return data.pid || 0;
  }

  async kill(pid: number, signal: string = 'SIGTERM'): Promise<void> {
    await this.sandbox.request('POST', `/api/v1/sandboxes/${this.sandbox.id}/processes/kill`, {
      pid,
      signal,
    });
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
    const rawHost = (options.host || (typeof process !== 'undefined' ? process.env.COMPUTE_HOST || process.env.COMPUTE_DAEMON : '') || 'http://127.0.0.1:18080').trim();
    const normalizedHost = (rawHost.startsWith('http://') || rawHost.startsWith('https://') ? rawHost : `http://${rawHost}`).replace(/\/+$/, '');
    const apiKey = (options.apiKey || (typeof process !== 'undefined' ? process.env.COMPUTE_API_KEY : undefined) || '').trim() || undefined;

    const headers: Record<string, string> = { 'Content-Type': 'application/json' };
    if (apiKey) {
      headers['Authorization'] = `Bearer ${apiKey}`;
      headers['X-API-Key'] = apiKey;
    }

    const signal = options.timeout && options.timeout > 0 && typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function'
      ? AbortSignal.timeout(options.timeout * 1000)
      : undefined;

    // 1. Create sandbox
    const createRes = await fetch(`${normalizedHost}/api/v1/sandboxes`, {
      method: 'POST',
      headers,
      signal,
      body: JSON.stringify({
        template: options.template,
        image: options.image,
        runtime: options.runtime,
        tier: options.tier,
        vcpus: options.vcpus,
        memory_mb: options.memoryMb,
        disk_mb: options.diskMb,
        name: options.name,
        ssh_password: options.sshPassword,
        network_isolation: options.networkIsolation,
        isolated: options.isolated,
        startup_script: options.startupScript,
      }),
    });

    if (!createRes.ok) {
      const errText = await createRes.text();
      throw new Error(`Failed to create sandbox (${createRes.status}): ${errText}`);
    }

    const data = await createRes.json();
    const sandboxId = data.id;

    // 2. Run sandbox; clean up the created sandbox if boot fails to avoid leaks.
    try {
      const runRes = await fetch(`${normalizedHost}/api/v1/sandboxes/${sandboxId}/run`, {
        method: 'POST',
        headers,
        signal,
      });

      if (!runRes.ok) {
        const errText = await runRes.text();
        throw new Error(`Failed to start sandbox (${runRes.status}): ${errText}`);
      }
    } catch (err) {
      if (sandboxId) {
        try {
          await fetch(`${normalizedHost}/api/v1/sandboxes/${sandboxId}`, {
            method: 'DELETE',
            headers,
          });
        } catch {
          // Best-effort cleanup
        }
      }
      throw err;
    }

    return new Sandbox(sandboxId, normalizedHost, apiKey, options.timeout);
  }

  static connect(id: string, options: { host?: string; apiKey?: string; timeout?: number } = {}): Sandbox {
    const rawHost = (options.host || (typeof process !== 'undefined' ? process.env.COMPUTE_HOST || process.env.COMPUTE_DAEMON : '') || 'http://127.0.0.1:18080').trim();
    const normalizedHost = (rawHost.startsWith('http://') || rawHost.startsWith('https://') ? rawHost : `http://${rawHost}`).replace(/\/+$/, '');
    const apiKey = (options.apiKey || (typeof process !== 'undefined' ? process.env.COMPUTE_API_KEY : undefined) || '').trim() || undefined;
    return new Sandbox(id, normalizedHost, apiKey, options.timeout);
  }

  /**
   * Publish a guest port and return its serve URL. Every exposure gets its own
   * origin (a subdomain or a dedicated port), so apps that redirect or use
   * absolute paths work unchanged. Private exposures return a short-lived
   * token URL.
   */
  async exposePort(
    port: number,
    options: { public?: boolean; subdomain?: string } = {}
  ): Promise<{ url: string; public_url: string; public: boolean; expires_at?: string }> {
    const body: Record<string, unknown> = { guest_port: port };
    if (options.public !== undefined) body.public = options.public;
    if (options.subdomain) body.subdomain = options.subdomain;
    const pf = await (await this.request('POST', `/api/v1/sandboxes/${this.id}/expose`, body)).json();
    if (pf && pf.public === false) {
      const token = await this.request('POST', `/api/v1/sandboxes/${this.id}/serve-token`, { guest_port: port });
      return token.json();
    }
    return { url: pf.public_url, public_url: pf.public_url, public: true };
  }

  async setNetworkIsolation(mode: NetworkIsolationMode): Promise<any> {
    const res = await this.request('POST', `/api/v1/sandboxes/${this.id}/network-isolation`, {
      network_isolation: mode,
    });
    return res.json();
  }

  async kill(): Promise<void> {
    await this.request('DELETE', `/api/v1/sandboxes/${this.id}`);
  }

  async request(method: string, path: string, body?: any): Promise<Response> {
    const headers: Record<string, string> = {};
    if (this.apiKey) {
      headers['Authorization'] = `Bearer ${this.apiKey}`;
      headers['X-API-Key'] = this.apiKey;
    }
    if (body) {
      headers['Content-Type'] = 'application/json';
    }

    const signal = this.timeout && this.timeout > 0 && typeof AbortSignal !== 'undefined' && typeof AbortSignal.timeout === 'function'
      ? AbortSignal.timeout(this.timeout * 1000)
      : undefined;

    const res = await fetch(`${this.host}${path}`, {
      method,
      headers,
      signal,
      body: body ? JSON.stringify(body) : undefined,
    });

    if (!res.ok) {
      const err = await res.text();
      throw new Error(`Compute API Error (${res.status}): ${err}`);
    }

    return res;
  }
}
