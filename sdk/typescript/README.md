# @compute/sdk

Official TypeScript & JavaScript client for launching and interacting with Compute declarative `/api/v1/` sandboxes.

## Installation

```bash
npm install @compute/sdk
```

## Quickstart

```typescript
import { Sandbox } from '@compute/sdk';

async function main() {
  // 1. Provision a sandbox and wait until status.phase === 'Running'
  const sandbox = await Sandbox.create({
    name: 'dev-box',
    runtime: 'firecracker',
    imageRef: 'ubuntu-24.04',
    tier: '1vcpu',
  });

  // 2. Run shell command
  const res = await sandbox.commands.run('node -e "console.log(1 + 1)"');
  console.log(res.stdout); // 2

  // 3. Write & read files (backed by exec + base64)
  await sandbox.files.write('/workspace/server.js', 'console.log("running")');
  const code = await sandbox.files.read('/workspace/server.js');
  console.log(code);

  // 4. Port forwards & ingress routes
  const pf = await sandbox.exposePort(3000);
  const route = await sandbox.createIngress('app.example.com', 3000);
  console.log(pf, route);

  // 5. Lifecycle & cleanup
  await sandbox.pause();
  await sandbox.resume();
  await sandbox.stop();
  await sandbox.start();
  await sandbox.kill();
}

main().catch(console.error);
```
