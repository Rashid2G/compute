import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import test from 'node:test';

const WEB_DIR = path.resolve(import.meta.dirname, '..');
const REPO_ROOT = path.resolve(WEB_DIR, '..');
const ASSETS_DIR = path.join(REPO_ROOT, 'internal', 'gui', 'assets');

test('built internal/gui/assets contains index.html, app.js, app.css, and targets declarative API', async () => {
  const [html, css] = await Promise.all([
    fs.readFile(path.join(ASSETS_DIR, 'index.html'), 'utf8'),
    fs.readFile(path.join(ASSETS_DIR, 'app.css'), 'utf8'),
  ]);

  assert.ok(html.includes('app.js'), 'index.html must reference app.js');
  assert.ok(html.includes('app.css'), 'index.html must reference app.css');
  assert.ok(css.length > 0, 'app.css must be non-empty');

  const chunksDir = path.join(ASSETS_DIR, 'assets');
  const chunkFiles = (await fs.readdir(chunksDir))
    .filter((f) => f.endsWith('.js'))
    .map((f) => path.join(chunksDir, f));
  const jsFiles = [path.join(ASSETS_DIR, 'app.js'), ...chunkFiles];
  const bundle = (
    await Promise.all(jsFiles.map((f) => fs.readFile(f, 'utf8')))
  ).join('\n');

  assert.ok(bundle.includes('/api/v1/sandboxes'), 'bundle must target /api/v1/sandboxes');
  assert.ok(bundle.includes('/api/v1/watch'), 'bundle must target /api/v1/watch');
  assert.ok(bundle.includes('compute_token'), 'bundle must store JWT in compute_token');
  assert.ok(!bundle.includes('/api/v1/vms'), 'bundle must not reference removed /api/v1/vms endpoint');
});
