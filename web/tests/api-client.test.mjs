import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import test from 'node:test';

const WEB_DIR = path.resolve(import.meta.dirname, '..');
const API_TS = path.join(WEB_DIR, 'src', 'lib', 'api.ts');
const TYPES_TS = path.join(WEB_DIR, 'src', 'lib', 'types.ts');
const HOOK_TS = path.join(WEB_DIR, 'src', 'hooks', 'use-cluster.ts');
const CONSOLE_TSX = path.join(WEB_DIR, 'src', 'components', 'sandbox-console-dialog.tsx');
const DETAIL_DRAWER_TSX = path.join(WEB_DIR, 'src', 'components', 'sandbox-detail-drawer.tsx');
const SANDBOXES_TSX = path.join(WEB_DIR, 'src', 'pages', 'sandboxes.tsx');
const NODES_TSX = path.join(WEB_DIR, 'src', 'pages', 'nodes.tsx');

test('types.ts re-exports generated declarative types', async () => {
  const src = await fs.readFile(TYPES_TS, 'utf8');
  const gen = await fs.readFile(path.join(WEB_DIR, 'src', 'lib', 'types.generated.ts'), 'utf8');
  assert.match(src, /export \* from '\.\/types\.generated'/);
  assert.match(gen, /export interface ClusterOverview/);
  assert.match(gen, /export interface CreateSandboxRequest/);
  assert.match(gen, /export interface ConsoleResizeMessage/);
});

test('use-cluster.ts gates admin-only listNodes and nodes.tsx uses ws nodelink URL', async () => {
  const hookSrc = await fs.readFile(HOOK_TS, 'utf8');
  assert.match(hookSrc, /isAdmin/);
  assert.match(hookSrc, /err\.status === 403/);
  const nodesSrc = await fs.readFile(NODES_TSX, 'utf8');
  assert.match(nodesSrc, /\/api\/v1\/nodelink/);
  assert.match(nodesSrc, /replace\(\/\^http\/, 'ws'\)/);
});

test('api.ts exposes all declarative /api/v1/ endpoints and compute_token storage', async () => {
  const src = await fs.readFile(API_TS, 'utf8');

  assert.match(src, /TOKEN_STORAGE_KEY\s*=\s*'compute_token'/);

  const requiredMethods = [
    'login(',
    'me(',
    'overview(',
    'health(',
    'ready(',
    'version(',
    'listNodes(',
    'updateNode(',
    'deleteNode(',
    'createNodeToken(',
    'listNodeTokens(',
    'listSandboxes(',
    'createSandbox(',
    'bulkCreateSandboxes(',
    'bulkSandboxAction(',
    'getSandbox(',
    'deleteSandbox(',
    'startSandbox(',
    'stopSandbox(',
    'pauseSandbox(',
    'resumeSandbox(',
    'hibernateSandbox(',
    'execSandbox(',
    'listNetworks(',
    'createNetwork(',
    'deleteNetwork(',
    'listNetworkEndpoints(',
    'listVolumes(',
    'createVolume(',
    'resizeVolume(',
    'deleteVolume(',
    'createVolumeSnapshot(',
    'listVolumeSnapshots(',
    'attachVolume(',
    'detachVolume(',
    'listJobs(',
    'createJob(',
    'deleteJob(',
    'listArtifacts(',
    'createArtifact(',
    'deleteArtifact(',
    'listMigrations(',
    'createMigration(',
    'deleteMigration(',
    'listIngressRoutes(',
    'createIngressRoute(',
    'deleteIngressRoute(',
    'listPortForwards(',
    'createPortForward(',
    'deletePortForward(',
    'listAPIKeys(',
    'createAPIKey(',
    'deleteAPIKey(',
    'listAuditEvents(',
  ];

  for (const method of requiredMethods) {
    assert.ok(src.includes(method), `api.ts missing method: ${method}`);
  }

  assert.ok(src.includes('/api/v1/watch'), 'api.ts must define /api/v1/watch WS helper');
  assert.ok(
    src.includes('/api/v1/sandboxes/${enc(sandboxId)}/console'),
    'api.ts must define /api/v1/sandboxes/{id}/console WS helper',
  );
});

test('use-cluster.ts subscribes to /api/v1/watch and syncs declarative collections', async () => {
  const src = await fs.readFile(HOOK_TS, 'utf8');
  assert.ok(src.includes('openWatchWebSocket'));
  assert.ok(src.includes('api.overview()'));
  assert.ok(src.includes('api.listNodes()'));
  assert.ok(src.includes('api.listSandboxes()'));
  assert.ok(src.includes('api.listNetworks()'));
  assert.ok(src.includes('api.listVolumes()'));
  assert.ok(src.includes('api.listJobs()'));
  assert.ok(src.includes('api.listArtifacts()'));
  assert.ok(src.includes('api.listMigrations()'));
  assert.ok(src.includes('api.listIngressRoutes()'));
  assert.ok(src.includes('api.listPortForwards()'));
});

test('console dialog sends PTY resize frames over WebSocket', async () => {
  const src = await fs.readFile(CONSOLE_TSX, 'utf8');
  assert.ok(src.includes('openConsoleWebSocket'));
  assert.ok(src.includes('term.onResize'));
  assert.ok(src.includes('JSON.stringify(msg)'));
});

test('nodes page renders kubeadm compute cluster join and compute-worker commands', async () => {
  const src = await fs.readFile(NODES_TSX, 'utf8');
  assert.ok(src.includes('compute cluster join'));
  assert.ok(src.includes('compute-worker --server'));
  assert.ok(src.includes('--token'));
});

test('sandboxes page supports bulk create, bulk actions, runtime cards, and detail drawer', async () => {
  const src = await fs.readFile(SANDBOXES_TSX, 'utf8');
  assert.ok(src.includes('api.bulkCreateSandboxes('));
  assert.ok(src.includes('api.bulkSandboxAction('));
  assert.ok(src.includes('Select all sandboxes'));
  assert.ok(src.includes('Bulk sandbox actions'));
  assert.ok(src.includes('Start All'));
  assert.ok(src.includes('Stop All'));
  assert.ok(src.includes('Pause All'));
  assert.ok(src.includes('Resume All'));
  assert.ok(src.includes('Delete All'));
  assert.ok(src.includes('Firecracker MicroVM'));
  assert.ok(src.includes('QEMU Full VM'));
  assert.ok(src.includes('Podman Container'));
  assert.ok(src.includes('docker.io/library/alpine:3.20'));
  assert.ok(src.includes('SandboxDetailDrawer'));
});

test('sandbox detail drawer renders conditions timeline and quick exec runner', async () => {
  const src = await fs.readFile(DETAIL_DRAWER_TSX, 'utf8');
  for (const cond of [
    'Scheduled',
    'ArtifactReady',
    'StorageReady',
    'NetworkReady',
    'RuntimeReady',
    'GuestAgentReady',
  ]) {
    assert.ok(src.includes(cond), `detail drawer missing condition: ${cond}`);
  }
  assert.ok(src.includes('api.execSandbox('));
  assert.ok(src.includes('Open Interactive Terminal'));
});
