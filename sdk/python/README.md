# Compute Python SDK

Official Python client for launching and interacting with Compute declarative `/api/v1/` sandboxes.

## Installation

```bash
pip install compute-sdk
```

## Quickstart

```python
from compute import Sandbox

# 1. Provision a sandbox and wait until status.phase == "Running"
sandbox = Sandbox.create(
    name="dev-box",
    runtime="firecracker",
    image_ref="ubuntu-24.04",
    tier="1vcpu",
)

# 2. Execute shell commands
result = sandbox.commands.run("python3 -c 'import sys; print(sys.version)'")
print(result.stdout)

# 3. Read & Write Files (backed by exec + base64)
sandbox.files.write("/workspace/hello.py", "print('Hello from sandbox!')")
code = sandbox.files.read("/workspace/hello.py")
print(code)

# 4. Process Management
pid = sandbox.process.start("python3 -m http.server 8080", cwd="/workspace")
print(f"Server running with PID {pid}")

# 5. Port Forwards & Ingress Routes
pf = sandbox.expose_port(8080)
route = sandbox.create_ingress("app.example.com", 8080)

# 6. Lifecycle & cleanup
sandbox.pause()
sandbox.resume()
sandbox.stop()
sandbox.start()
sandbox.kill()
```

### Context Manager Support

```python
with Sandbox.create(image_ref="ubuntu-24.04") as sandbox:
    res = sandbox.commands.run("echo 'Instant ephemeral sandbox'")
    print(res.stdout)
# Automatically deleted when exiting context
```
