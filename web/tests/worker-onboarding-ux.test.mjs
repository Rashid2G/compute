import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs/promises';
import { existsSync } from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import test from 'node:test';

const WEB_DIR = path.resolve(import.meta.dirname, '..');
const REPO_ROOT = path.resolve(WEB_DIR, '..');
const ASSETS_DIR = path.join(REPO_ROOT, 'internal', 'gui', 'assets');

function findChromium() {
  const candidates = [
    process.env.CHROME_BIN,
    process.env.CHROMIUM_BIN,
    '/usr/bin/chromium',
    '/usr/bin/chromium-browser',
    '/usr/bin/google-chrome',
  ].filter(Boolean);
  return candidates.find((p) => existsSync(p)) || null;
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

function encodeWSFrame(opcode, payloadBuf) {
  const len = payloadBuf.length;
  let header;
  if (len < 126) {
    header = Buffer.from([0x80 | opcode, len]);
  } else if (len < 65536) {
    header = Buffer.alloc(4);
    header[0] = 0x80 | opcode;
    header[1] = 126;
    header.writeUInt16BE(len, 2);
  } else {
    header = Buffer.alloc(10);
    header[0] = 0x80 | opcode;
    header[1] = 127;
    header.writeBigUInt64BE(BigInt(len), 2);
  }
  return Buffer.concat([header, payloadBuf]);
}

function sendWSText(socket, text) {
  if (socket.destroyed || !socket.writable) return;
  socket.write(encodeWSFrame(0x1, Buffer.from(text, 'utf8')));
}

function createMockServer() {
  const adminUser = {
    id: 'usr-admin',
    username: 'admin',
    email: 'admin@compute.local',
    role: 'admin',
    created_at: new Date().toISOString(),
  };

  let workers = [
    {
      id: 'nod-local',
      name: 'control-plane-01',
      role: 'master',
      pool_id: 'default',
      status: 'ready',
      underlay_ip: '10.0.0.10',
      arch: 'amd64',
      total_vcpus: 8,
      total_mem_mb: 16384,
      total_disk_mb: 102400,
      used_vcpus: 2,
      used_mem_mb: 2048,
      used_disk_mb: 10240,
      last_heartbeat: new Date().toISOString(),
    },
  ];
  const pools = [
    { id: 'pool-default', name: 'default' },
    { id: 'pool-gpu', name: 'gpu-west' },
  ];
  let invites = [];
  let reachabilityMode = 'reachable';
  const activeSockets = new Set();

  function currentReachability() {
    if (reachabilityMode === 'loopback') {
      return {
        listen_addr: '127.0.0.1:18080',
        loopback_only: true,
        recommended_url: 'http://127.0.0.1:18080',
        candidate_urls: ['http://192.168.1.50:18080'],
        warning:
          'Control plane is listening on loopback only (127.0.0.1:18080). Remote workers cannot connect.',
        remediation: 'sudo computed expose --restart',
        tailscale: {
          available: true,
          running: true,
          backend_state: 'Running',
          dns_name: 'cp.tailnet.ts.net',
          tailscale_ip: '100.64.0.5',
          serve_active: false,
          serve_target: 'https://127.0.0.1:18080',
        },
      };
    }
    return {
      listen_addr: '0.0.0.0:18080',
      loopback_only: false,
      public_url: 'https://cp.tailnet.ts.net',
      recommended_url: 'https://cp.tailnet.ts.net',
      candidate_urls: [
        'https://cp.tailnet.ts.net',
        'http://192.168.1.50:18080',
      ],
      tailscale: {
        available: true,
        running: true,
        backend_state: 'Running',
        dns_name: 'cp.tailnet.ts.net',
        tailscale_ip: '100.64.0.5',
        serve_active: true,
        serve_port: 443,
        serve_url: 'https://cp.tailnet.ts.net',
        serve_target: 'http://127.0.0.1:18080',
      },
    };
  }

  function buildSnapshot() {
    return {
      type: 'snapshot',
      health: { status: 'ok', version: 'test' },
      stats: {
        total_vms: 0,
        running_vms: 0,
        stopped_vms: 0,
        paused_vms: 0,
        total_vcpus: 8,
        running_vcpus: 0,
        total_memory_mb: 16384,
        running_memory_mb: 0,
      },
      vms: [],
      images: [],
      templates: [],
      volumes: [],
      allocations: [],
      network_config: { bridge_name: 'fcbr0', subnet: '172.16.0.0/16' },
      port_forwards: [],
      workers,
      pools,
      worker_tokens: [],
      node_invites: invites,
      scheduling_policy: {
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
      },
      config: {
        server: { listen: '0.0.0.0:18080', mode: 'master' },
        defaults: { vcpus: 2, memory_mb: 2048, disk_size_mb: 20480 },
      },
      events: [],
    };
  }

  const mime = {
    '.html': 'text/html; charset=utf-8',
    '.js': 'application/javascript; charset=utf-8',
    '.css': 'text/css; charset=utf-8',
    '.svg': 'image/svg+xml',
    '.png': 'image/png',
    '.json': 'application/json',
    '.woff2': 'font/woff2',
  };

  const server = http.createServer(async (req, res) => {
    const u = new URL(req.url, 'http://127.0.0.1');
    const p = u.pathname;

    let rawBody = '';
    if (req.method === 'POST' || req.method === 'PUT' || req.method === 'PATCH') {
      for await (const chunk of req) rawBody += chunk;
    }
    let body = {};
    if (rawBody) {
      try {
        body = JSON.parse(rawBody);
      } catch {}
    }

    const json = (status, data) => {
      res.writeHead(status, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify(data));
    };

    if (p.startsWith('/api/v1/')) {
      if (p === '/api/v1/auth/status') {
        return json(200, {
          auth_enabled: true,
          signup_enabled: false,
          admin_username: 'admin',
        });
      }
      if (p === '/api/v1/auth/me') {
        return json(200, { user: adminUser });
      }
      if (p === '/api/v1/nodes/reachability' && req.method === 'GET') {
        return json(200, currentReachability());
      }
      if (p === '/api/v1/nodes/invites' && req.method === 'GET') {
        return json(200, invites);
      }
      if (p === '/api/v1/nodes/invites' && req.method === 'POST') {
        const idx = invites.length + 1;
        const origin = (
          body.control_plane_url || currentReachability().recommended_url
        ).replace(/\/+$/, '');
        const inv = {
          id: `inv-${idx}`,
          token_prefix: `cmpj_test${idx}`,
          token: `cmpj_test${idx}_secret_token`,
          name: body.name || '',
          pool_id: body.pool_id || 'default',
          runtimes: body.runtimes || ['auto'],
          auto_provision: Boolean(body.auto_provision),
          reusable: Boolean(body.reusable),
          max_uses: body.max_uses ?? 1,
          use_count: 0,
          expires_at: Math.floor(Date.now() / 1000) + (body.expires_in_seconds || 86400),
          created_at: Math.floor(Date.now() / 1000),
          control_plane_url: origin,
        };
        invites = [inv, ...invites];
        return json(201, inv);
      }
      if (p === '/api/v1/workers' && req.method === 'GET') {
        return json(200, workers);
      }
      if (p === '/api/v1/pools' && req.method === 'GET') {
        return json(200, pools);
      }
      if (
        (p === '/api/v1/workers/tokens' || p === '/api/v1/worker-tokens') &&
        req.method === 'GET'
      ) {
        return json(200, []);
      }
      if (p === '/api/v1/health') return json(200, { status: 'ok' });
      return json(200, {});
    }

    const rel = p === '/' ? 'index.html' : p.replace(/^\/+/, '');
    const filePath = path.join(ASSETS_DIR, rel);
    try {
      const data = await fs.readFile(filePath);
      const ext = path.extname(filePath);
      res.writeHead(200, {
        'Content-Type': mime[ext] || 'application/octet-stream',
      });
      res.end(data);
    } catch {
      const indexHtml = await fs.readFile(path.join(ASSETS_DIR, 'index.html'));
      res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' });
      res.end(indexHtml);
    }
  });

  server.on('upgrade', (req, socket) => {
    const u = new URL(req.url, 'http://127.0.0.1');
    if (u.pathname !== '/api/v1/ws') {
      socket.destroy();
      return;
    }
    const key = req.headers['sec-websocket-key'];
    if (!key) {
      socket.destroy();
      return;
    }
    const accept = crypto
      .createHash('sha1')
      .update(key + '258EAFA5-E914-47DA-95CA-C5AB0DC85B11')
      .digest('base64');
    socket.write(
      [
        'HTTP/1.1 101 Switching Protocols',
        'Upgrade: websocket',
        'Connection: Upgrade',
        `Sec-WebSocket-Accept: ${accept}`,
        '',
        '',
      ].join('\r\n'),
    );
    activeSockets.add(socket);
    socket.on('close', () => activeSockets.delete(socket));
    socket.on('error', () => activeSockets.delete(socket));
    sendWSText(socket, JSON.stringify(buildSnapshot()));
  });

  return {
    server,
    setReachabilityMode: (mode) => {
      reachabilityMode = mode;
    },
    broadcastNodeJoined: (payload) => {
      const msg = JSON.stringify({ type: 'node.joined', ...payload });
      for (const sock of activeSockets) {
        sendWSText(sock, msg);
      }
    },
    closeAllSockets: () => {
      for (const sock of activeSockets) {
        try {
          sock.destroy();
        } catch {}
      }
      activeSockets.clear();
    },
  };
}

class CDPClient {
  constructor(wsUrl) {
    this.ws = new WebSocket(wsUrl);
    this.nextId = 1;
    this.pending = new Map();
  }
  async connect() {
    await new Promise((resolve, reject) => {
      this.ws.addEventListener('open', resolve, { once: true });
      this.ws.addEventListener('error', reject, { once: true });
    });
    this.ws.addEventListener('message', (ev) => {
      const msg = JSON.parse(ev.data);
      if (msg.id && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) reject(new Error(msg.error.message));
        else resolve(msg.result);
      }
    });
  }
  send(method, params = {}) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }
  async evalJS(expression) {
    const res = await this.send('Runtime.evaluate', {
      expression,
      returnByValue: true,
      awaitPromise: true,
    });
    if (res.exceptionDetails) {
      throw new Error(`JS error: ${JSON.stringify(res.exceptionDetails)}`);
    }
    return res.result?.value;
  }
  close() {
    this.ws.close();
  }
}

async function waitFor(cdp, expr, timeoutMs = 5000, label = expr) {
  const start = Date.now();
  while (Date.now() - start < timeoutMs) {
    const val = await cdp.evalJS(expr);
    if (val) return val;
    await sleep(60);
  }
  throw new Error(`Timed out waiting for: ${label}`);
}

test('streamlined Add Worker onboarding, Tailscale scheme, command generation, and live node.joined UX', async (t) => {
  const chromeBin = findChromium();
  if (!chromeBin) {
    t.skip('Chromium binary not found; skipping browser UI test');
    return;
  }
  if (!existsSync(path.join(ASSETS_DIR, 'index.html'))) {
    throw new Error(`Built GUI assets missing at ${ASSETS_DIR}`);
  }

  const mock = createMockServer();
  await new Promise((resolve) => mock.server.listen(0, '127.0.0.1', resolve));
  const { port } = mock.server.address();
  const baseUrl = `http://127.0.0.1:${port}/`;

  const userDataDir = await fs.mkdtemp('/tmp/compute-worker-onboarding-');
  const chrome = spawn(
    chromeBin,
    [
      '--headless=new',
      '--no-sandbox',
      '--disable-gpu',
      '--disable-dev-shm-usage',
      '--remote-debugging-port=0',
      `--user-data-dir=${userDataDir}`,
      'about:blank',
    ],
    { stdio: ['ignore', 'pipe', 'pipe'] },
  );

  let stderr = '';
  chrome.stderr.on('data', (d) => {
    stderr += d.toString();
  });

  let cdp;
  try {
    let debugPort = null;
    for (let i = 0; i < 60; i++) {
      const m = stderr.match(/DevTools listening on ws:\/\/127\.0\.0\.1:(\d+)\//);
      if (m) {
        debugPort = Number(m[1]);
        break;
      }
      await sleep(100);
    }
    assert.ok(debugPort, `Chrome DevTools port not found. stderr=${stderr}`);

    const targets = await fetch(`http://127.0.0.1:${debugPort}/json/list`).then(
      (r) => r.json(),
    );
    const pageTarget = targets.find((x) => x.type === 'page');
    assert.ok(pageTarget?.webSocketDebuggerUrl, 'Page target not found');

    cdp = new CDPClient(pageTarget.webSocketDebuggerUrl);
    await cdp.connect();
    await cdp.send('Page.enable');
    await cdp.send('Runtime.enable');

    // Navigate to Worker Nodes page
    await cdp.send('Page.navigate', { url: `${baseUrl}#/workers` });
    await waitFor(
      cdp,
      `(document.body?.innerText || '').includes('Worker Nodes') && (document.body?.innerText || '').includes('Add Worker')`,
      8000,
      'workers page loaded',
    );

    // 1. Verify ONE obvious golden path in header (Add Worker, no Legacy Token or Invite Node button)
    const headerCheck = await cdp.evalJS(`(() => {
      const buttons = Array.from(document.querySelectorAll('button')).map((b) => b.innerText.trim());
      return {
        hasAddWorker: buttons.includes('Add Worker'),
        hasLegacyTokenHeader: buttons.includes('Legacy Token'),
        hasInviteNodeHeader: buttons.includes('Invite Node'),
      };
    })()`);
    assert.equal(headerCheck.hasAddWorker, true, 'Header must have Add Worker button');
    assert.equal(headerCheck.hasLegacyTokenHeader, false, 'Header must NOT have competing Legacy Token button');
    assert.equal(headerCheck.hasInviteNodeHeader, false, 'Header must NOT have old Invite Node button');

    // 2. Open Add Worker when control plane is already reachable
    await cdp.evalJS(`Array.from(document.querySelectorAll('button')).find((b) => b.innerText.trim() === 'Add Worker').click()`);
    await waitFor(
      cdp,
      `document.querySelector('[role="dialog"][aria-label="Add Worker"]') !== null && (document.body?.innerText || '').includes('Reachable at')`,
      5000,
      'reachable Add Worker modal',
    );

    const step1Reachable = await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      const changeBtn = Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.includes('Change address / Tailscale'));
      const advBtn = Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.includes('Advanced options'));
      const legacyBtn = Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.includes('Need a legacy static token?'));
      return {
        text: dialog.innerText,
        addressInputHidden: dialog.querySelector('input[aria-label="Control plane address"]') === null,
        changeBtnExpanded: changeBtn?.getAttribute('aria-expanded'),
        advBtnExpanded: advBtn?.getAttribute('aria-expanded'),
        hasDefaultSummary: dialog.innerText.includes('Auto-detect runtimes · Single-use · 24h'),
        hasLegacyLink: Boolean(legacyBtn),
      };
    })()`);
    assert.equal(step1Reachable.addressInputHidden, true, 'Control plane address editor should be collapsed when already reachable');
    assert.equal(step1Reachable.changeBtnExpanded, 'false', 'Change address toggle should start collapsed');
    assert.equal(step1Reachable.advBtnExpanded, 'false', 'Advanced options should start collapsed');
    assert.equal(step1Reachable.hasDefaultSummary, true, 'Advanced options summary should show default values');
    assert.equal(step1Reachable.hasLegacyLink, true, 'Footer should include subtle legacy static token link');

    // Expand Change address / Tailscale toggle
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.includes('Change address / Tailscale')).click();
    })()`);
    await waitFor(
      cdp,
      `document.querySelector('input[aria-label="Control plane address"]') !== null`,
      3000,
      'address editor expanded',
    );

    // Click legacy static token link -> closes modal and opens legacy token drawer
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.includes('Need a legacy static token?')).click();
    })()`);
    await waitFor(
      cdp,
      `document.querySelector('[role="dialog"][aria-label="Add Worker"]') === null && (document.body?.innerText || '').includes('Legacy Static Worker Token')`,
      3000,
      'legacy token drawer opened',
    );
    // Close legacy token drawer
    await cdp.evalJS(`document.querySelector('button[aria-label="Close legacy worker token form"]').click()`);

    // 3. Switch to loopback-only mode with HTTPS serve_target to test loopback callout & Tailscale scheme fix
    mock.setReachabilityMode('loopback');
    await cdp.evalJS(`Array.from(document.querySelectorAll('button')).find((b) => b.innerText.trim() === 'Add Worker').click()`);
    await waitFor(
      cdp,
      `document.querySelector('[role="dialog"][aria-label="Add Worker"] [role="alert"]') !== null`,
      5000,
      'loopback warning shown',
    );

    const loopbackState = await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      const btns = Array.from(dialog.querySelectorAll('button')).map((b) => b.innerText.trim());
      return {
        hasTailscaleIPHttps: btns.some((t) => t.includes('https://100.64.0.5:18080')),
        hasTailscaleIPHttp: btns.some((t) => t.includes('http://100.64.0.5:18080')),
        hasCandidatePill: btns.some((t) => t.includes('http://192.168.1.50:18080')),
      };
    })()`);
    assert.equal(loopbackState.hasTailscaleIPHttps, true, 'TailscaleServePanel must use https:// when daemon serve_target is https://');
    assert.equal(loopbackState.hasTailscaleIPHttp, false, 'TailscaleServePanel must NOT hardcode http:// when TLS is active');
    assert.equal(loopbackState.hasCandidatePill, true, 'Detected LAN candidate pill must be shown');

    // 4. Create join command with default (auto-detect) runtimes -> Step 2
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.includes('Create Join Command')).click();
    })()`);
    await waitFor(
      cdp,
      `(document.body?.innerText || '').includes('One-line Linux Install') && (document.body?.innerText || '').includes('Waiting for worker to connect...')`,
      5000,
      'step 2 rendered',
    );

    const step2Primary = await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      const pre = dialog.querySelector('pre')?.innerText || '';
      return {
        text: dialog.innerText,
        pre,
      };
    })()`);
    assert.ok(step2Primary.text.toLowerCase().includes('recommended'), 'Primary command must be marked Recommended');
    assert.ok(
      step2Primary.text.includes('Downloads compute-worker, installs the systemd service, and connects automatically'),
      'Primary command must show concise 1-line explanation',
    );
    assert.ok(step2Primary.pre.includes('curl -fsSL'), 'Primary command must be curl | sh');
    assert.ok(!step2Primary.pre.includes('--runtimes'), 'Default auto-detect install command must omit --runtimes');

    // Switch to Manual Binary tab -> verify --run present and --runtimes omitted
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('[role="tab"]')).find((b) => b.innerText.includes('Manual Binary')).click();
    })()`);
    const manualDefaultCmd = await cdp.evalJS(`document.querySelector('[role="dialog"][aria-label="Add Worker"] pre').innerText`);
    assert.ok(manualDefaultCmd.includes('compute-worker join'), 'Manual Binary must use compute-worker join');
    assert.ok(manualDefaultCmd.includes('--run'), 'Manual Binary must pass --run');
    assert.ok(!manualDefaultCmd.includes('--runtimes'), 'Manual Binary must omit --runtimes when using default auto-detect');

    // 5. Broadcast node.joined with zero hardware specs -> graceful "Detecting hardware..." fallback
    mock.broadcastNodeJoined({
      node: {
        id: 'nod-new-1',
        name: 'worker-edge-01',
        pool_id: 'default',
        total_vcpus: 0,
        total_mem_mb: 0,
        total_disk_mb: 0,
      },
      runtimes: {
        firecracker: { kind: 'firecracker', available: true },
      },
    });
    await waitFor(
      cdp,
      `(document.body?.innerText || '').includes('Worker Connected!') && (document.body?.innerText || '').includes('Detecting hardware...')`,
      5000,
      'Worker Connected banner with Detecting hardware fallback',
    );

    // 6. Click Create Another, expand Advanced options, select custom runtimes (firecracker + podman), create join command
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.trim() === 'Create Another').click();
    })()`);
    await waitFor(
      cdp,
      `(document.body?.innerText || '').includes('Advanced options')`,
      3000,
      'back to step 1',
    );
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.includes('Advanced options')).click();
    })()`);
    await waitFor(
      cdp,
      `document.querySelector('#add-worker-advanced-options') !== null`,
      3000,
      'advanced options expanded',
    );
    await cdp.evalJS(`(() => {
      const adv = document.querySelector('#add-worker-advanced-options');
      Array.from(adv.querySelectorAll('button')).find((b) => b.innerText.trim() === 'firecracker').click();
      Array.from(adv.querySelectorAll('button')).find((b) => b.innerText.trim() === 'podman').click();
    })()`);
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.includes('Create Join Command')).click();
    })()`);
    await waitFor(
      cdp,
      `(document.body?.innerText || '').includes('One-line Linux Install') && (document.body?.innerText || '').includes('Waiting for worker to connect...')`,
      5000,
      'step 2 custom runtimes',
    );
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('[role="tab"]')).find((b) => b.innerText.includes('Manual Binary')).click();
    })()`);
    const manualCustomCmd = await cdp.evalJS(`document.querySelector('[role="dialog"][aria-label="Add Worker"] pre').innerText`);
    assert.ok(
      manualCustomCmd.includes("--runtimes 'firecracker,podman'"),
      `Manual Binary must include custom --runtimes flag, got: ${manualCustomCmd}`,
    );
    assert.ok(manualCustomCmd.includes('--run'), 'Manual Binary must still include --run');

    // 7. Broadcast node.joined with real hardware specs -> rendered in Worker Connected! banner
    mock.broadcastNodeJoined({
      node: {
        id: 'nod-new-2',
        name: 'worker-baremetal-02',
        pool_id: 'default',
        total_vcpus: 16,
        total_mem_mb: 32768,
        total_disk_mb: 512000,
      },
      runtimes: {
        firecracker: { kind: 'firecracker', available: true },
        podman: { kind: 'podman', available: true },
      },
    });
    await waitFor(
      cdp,
      `(document.body?.innerText || '').includes('Worker Connected!') && (document.body?.innerText || '').includes('16 vCPU')`,
      5000,
      'Worker Connected banner with real hardware specs',
    );
    const connectedText = await cdp.evalJS(`document.querySelector('[role="dialog"][aria-label="Add Worker"]').innerText`);
    assert.ok(connectedText.includes('worker-baremetal-02'), 'Must show joined worker name');
    assert.ok(connectedText.includes('16 vCPU'), 'Must show real vCPU count');
    assert.ok(connectedText.includes('32 GB RAM') || connectedText.includes('32.0 GB RAM'), `Must show real RAM, got: ${connectedText}`);
    assert.ok(connectedText.includes('500 GB disk'), 'Must show real disk size');

    // Click Done button -> modal closes
    await cdp.evalJS(`(() => {
      const dialog = document.querySelector('[role="dialog"][aria-label="Add Worker"]');
      Array.from(dialog.querySelectorAll('button')).find((b) => b.innerText.trim() === 'Done').click();
    })()`);
    await waitFor(
      cdp,
      `document.querySelector('[role="dialog"][aria-label="Add Worker"]') === null`,
      3000,
      'modal closed via Done',
    );
  } finally {
    if (cdp) cdp.close();
    mock.closeAllSockets();
    const exited = new Promise((resolve) => chrome.once('exit', resolve));
    chrome.kill('SIGKILL');
    await Promise.race([exited, sleep(1000)]);
    await new Promise((resolve) => mock.server.close(resolve));
    await fs.rm(userDataDir, { recursive: true, force: true }).catch(() => {});
  }
});
