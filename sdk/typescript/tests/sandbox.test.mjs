import assert from 'node:assert/strict';
import http from 'node:http';
import test from 'node:test';

import { Sandbox } from '../dist/index.js';

function startMockServer() {
  return new Promise((resolve) => {
    const server = http.createServer((req, res) => {
      let raw = '';
      req.on('data', (chunk) => {
        raw += chunk;
      });
      req.on('end', () => {
        const body = raw ? JSON.parse(raw) : {};
        res.setHeader('Content-Type', 'application/json');

        if (req.method === 'POST' && req.url === '/api/v1/sandboxes/sbx-1/exec') {
          const cmd = Array.isArray(body.command) ? body.command.join(' ') : '';
          if (cmd.includes('simulate-timeout')) {
            res.end(
              JSON.stringify({
                exit_code: 0,
                timed_out: true,
                stdout: '',
                stderr: Buffer.from('timed out').toString('base64'),
              })
            );
            return;
          }
          res.end(
            JSON.stringify({
              exit_code: 0,
              timed_out: false,
              stdout: Buffer.from('ok\n').toString('base64'),
              stderr: '',
              duration_ms: 5,
            })
          );
          return;
        }

        res.statusCode = 404;
        res.end(JSON.stringify({ code: 'not_found', message: 'not found' }));
      });
    });

    server.listen(0, '127.0.0.1', () => {
      const addr = server.address();
      resolve({ server, url: `http://127.0.0.1:${addr.port}` });
    });
  });
}

test('TypeScript SDK resolves COMPUTE_API_URL and COMPUTE_API_TOKEN', async () => {
  const prevUrl = process.env.COMPUTE_API_URL;
  const prevTok = process.env.COMPUTE_API_TOKEN;
  process.env.COMPUTE_API_URL = 'http://127.0.0.1:9999/';
  process.env.COMPUTE_API_TOKEN = 'tok-env';
  try {
    const sbx = Sandbox.connect('sbx-env');
    assert.equal(sbx.id, 'sbx-env');
  } finally {
    if (prevUrl === undefined) delete process.env.COMPUTE_API_URL;
    else process.env.COMPUTE_API_URL = prevUrl;
    if (prevTok === undefined) delete process.env.COMPUTE_API_TOKEN;
    else process.env.COMPUTE_API_TOKEN = prevTok;
  }
});

test('TypeScript SDK commands.run passes timeoutSec+15 and files.read fails on timedOut', async () => {
  const { server, url } = await startMockServer();
  try {
    const sbx = Sandbox.connect('sbx-1', { host: url, apiKey: 'k', timeout: 5 });

    let capturedTimeout;
    const origRequest = sbx.request.bind(sbx);
    sbx.request = async (method, path, body, timeoutSec) => {
      capturedTimeout = timeoutSec;
      return origRequest(method, path, body, timeoutSec);
    };

    const res = await sbx.commands.run('echo ok', { timeout: 90 });
    assert.equal(res.stdout, 'ok\n');
    assert.equal(res.timedOut, false);
    assert.equal(capturedTimeout, 105);

    await assert.rejects(() => sbx.files.read('/tmp/simulate-timeout'), /Timed out reading/);
  } finally {
    server.close();
  }
});
