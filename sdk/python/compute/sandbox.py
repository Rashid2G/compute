import base64
import os
import re
import shlex
import time
from dataclasses import dataclass
from typing import Any, Dict, List, Optional, Union

import requests

from .exceptions import (
    AuthenticationError,
    CommandExecutionError,
    ComputeError,
    SandboxNotFoundError,
)

DEFAULT_HOST = "http://127.0.0.1:8080"
_SIGNAL_RE = re.compile(r"^[A-Za-z0-9]+$")


def _resolve_host(host: Optional[str]) -> str:
    resolved = (
        host
        or os.getenv("COMPUTE_API_URL")
        or os.getenv("COMPUTE_HOST")
        or os.getenv("COMPUTE_DAEMON")
        or DEFAULT_HOST
    ).strip().rstrip("/")
    if not resolved.startswith("http://") and not resolved.startswith("https://"):
        resolved = "http://" + resolved
    return resolved


def _resolve_api_key(api_key: Optional[str]) -> Optional[str]:
    return (
        api_key
        or os.getenv("COMPUTE_API_TOKEN")
        or os.getenv("COMPUTE_API_KEY")
        or ""
    ).strip() or None


def _decode_b64_text(value: Optional[str]) -> str:
    if not value:
        return ""
    return base64.b64decode(value).decode("utf-8", errors="replace")


def _tier_resources(tier: Optional[str]) -> Dict[str, int]:
    if tier == "2vcpu":
        return {"milli_vcpu": 2000, "memory_mb": 2048, "disk_mb": 8192}
    if tier == "4vcpu":
        return {"milli_vcpu": 4000, "memory_mb": 4096, "disk_mb": 16384}
    return {"milli_vcpu": 1000, "memory_mb": 512, "disk_mb": 4096}


@dataclass
class ExecutionResult:
    stdout: str
    stderr: str
    exit_code: int
    duration_ms: int = 0
    timed_out: bool = False


class Commands:
    def __init__(self, sandbox: "Sandbox"):
        self._sandbox = sandbox

    def run(
        self,
        cmd: Union[str, List[str]],
        timeout: int = 60,
        user: Optional[str] = None,
        env: Optional[Dict[str, str]] = None,
        cwd: Optional[str] = None,
        stdin: Optional[Union[str, bytes]] = None,
        check: bool = True,
    ) -> ExecutionResult:
        """Execute a command inside the sandbox via POST /api/v1/sandboxes/{id}/exec."""
        if isinstance(cmd, str):
            command = ["/bin/sh", "-c", cmd]
            display_cmd = cmd
        else:
            command = [str(part) for part in cmd]
            display_cmd = " ".join(shlex.quote(part) for part in command)

        timeout_sec = int(timeout) if timeout and timeout > 0 else 60
        payload: Dict[str, Any] = {
            "command": command,
            "timeout_sec": timeout_sec,
        }
        if user:
            payload["user"] = user
        if env:
            payload["env"] = env
        if cwd:
            payload["work_dir"] = cwd
        if stdin is not None:
            raw = stdin.encode("utf-8") if isinstance(stdin, str) else stdin
            payload["stdin"] = base64.b64encode(raw).decode("ascii")

        resp = self._sandbox._request(
            "POST",
            f"/api/v1/sandboxes/{self._sandbox.id}/exec",
            json=payload,
            timeout=timeout_sec + 15,
        )
        data = resp.json()
        exit_code = data.get("exit_code", 0)
        stdout = _decode_b64_text(data.get("stdout"))
        stderr = _decode_b64_text(data.get("stderr"))
        duration_ms = data.get("duration_ms", 0)
        timed_out = bool(data.get("timed_out", False))

        if check and (timed_out or exit_code != 0):
            if timed_out:
                msg = f"Command '{display_cmd}' timed out after {timeout_sec}s: {stderr}"
            else:
                msg = f"Command '{display_cmd}' exited with code {exit_code}: {stderr}"
            raise CommandExecutionError(
                msg,
                exit_code=exit_code,
                stdout=stdout,
                stderr=stderr,
            )

        return ExecutionResult(
            stdout=stdout,
            stderr=stderr,
            exit_code=exit_code,
            duration_ms=duration_ms,
            timed_out=timed_out,
        )


class Filesystem:
    def __init__(self, sandbox: "Sandbox"):
        self._sandbox = sandbox

    def write(self, path: str, content: str, format: str = "text") -> None:
        """Write content to a file inside the sandbox (creates parent directories automatically)."""
        if format == "base64":
            b64_payload = "".join(content.split()).encode("ascii")
        else:
            b64_payload = base64.b64encode(content.encode("utf-8"))

        qpath = shlex.quote(path)
        script = f'mkdir -p -- "$(dirname -- {qpath})" && base64 -d > {qpath}'
        self._sandbox.commands.run(script, stdin=b64_payload)

    def read(self, path: str, format: str = "text") -> str:
        """Read content from a file inside the sandbox."""
        qpath = shlex.quote(path)
        res = self._sandbox.commands.run(f"base64 < {qpath}")
        compact = "".join(res.stdout.split())
        if format == "base64":
            return compact
        return base64.b64decode(compact).decode("utf-8", errors="replace")

    def list(self, path: str = "/workspace") -> List[Dict[str, Any]]:
        """List files and directories inside the sandbox."""
        qpath = shlex.quote(path)
        script = (
            f"d={qpath}; "
            'if [ ! -d "$d" ]; then echo "not a directory" >&2; exit 1; fi; '
            'for f in "$d"/* "$d"/.*; do '
            'name=${f##*/}; '
            'if [ "$name" = "." ] || [ "$name" = ".." ]; then continue; fi; '
            '[ -e "$f" ] || [ -L "$f" ] || continue; '
            'if [ -d "$f" ]; then is_dir=1; size=0; '
            'else is_dir=0; size=$(wc -c < "$f" 2>/dev/null | tr -d " " || echo 0); fi; '
            'printf "%s\\t%s\\t%s\\n" "$is_dir" "$size" "$name"; '
            "done"
        )
        res = self._sandbox.commands.run(script)
        entries: List[Dict[str, Any]] = []
        base = path.rstrip("/") or "/"
        for line in res.stdout.splitlines():
            if not line:
                continue
            parts = line.split("\t", 2)
            if len(parts) != 3:
                continue
            is_dir_str, size_str, name = parts
            full_path = f"/{name}" if base == "/" else f"{base}/{name}"
            entries.append(
                {
                    "name": name,
                    "path": full_path,
                    "is_dir": is_dir_str == "1",
                    "size": int(size_str) if size_str.isdigit() else 0,
                }
            )
        return entries

    def remove(self, path: str) -> None:
        """Delete a file or directory inside the sandbox."""
        self._sandbox.commands.run(f"rm -rf -- {shlex.quote(path)}")

    def mkdir(self, path: str) -> None:
        """Create a directory inside the sandbox."""
        self._sandbox.commands.run(f"mkdir -p -- {shlex.quote(path)}")


class ProcessManager:
    def __init__(self, sandbox: "Sandbox"):
        self._sandbox = sandbox

    def list(self) -> List[Dict[str, Any]]:
        """List all processes currently running inside the sandbox."""
        script = (
            "ps -eo pid=,ppid=,user=,pcpu=,pmem=,stat=,comm=,args= 2>/dev/null "
            "|| ps -o pid,ppid,user,stat,args"
        )
        res = self._sandbox.commands.run(script, check=False)
        processes: List[Dict[str, Any]] = []
        for line in res.stdout.splitlines():
            stripped = line.strip()
            if not stripped:
                continue
            parts = stripped.split(None, 7)
            if len(parts) < 5 or not parts[0].isdigit():
                continue
            is_gnu_ps = (
                len(parts) >= 8
                and parts[3].replace(".", "", 1).isdigit()
                and parts[4].replace(".", "", 1).isdigit()
            )
            if is_gnu_ps:
                processes.append(
                    {
                        "pid": int(parts[0]),
                        "ppid": int(parts[1]) if parts[1].isdigit() else 0,
                        "user": parts[2],
                        "cpu": float(parts[3]),
                        "memory": float(parts[4]),
                        "status": parts[5],
                        "command": parts[6],
                        "args": parts[7],
                    }
                )
            else:
                bb_parts = stripped.split(None, 4)
                full_args = bb_parts[4]
                cmd_parts = full_args.split(None, 1)
                processes.append(
                    {
                        "pid": int(bb_parts[0]),
                        "ppid": int(bb_parts[1]) if bb_parts[1].isdigit() else 0,
                        "user": bb_parts[2],
                        "cpu": 0.0,
                        "memory": 0.0,
                        "status": bb_parts[3],
                        "command": cmd_parts[0],
                        "args": full_args,
                    }
                )
        return processes

    def start(
        self,
        command: str,
        cwd: Optional[str] = None,
        env: Optional[Dict[str, str]] = None,
    ) -> int:
        """Start a background process inside the sandbox and return its PID."""
        qcmd = shlex.quote(command)
        script = f"nohup /bin/sh -c {qcmd} >/dev/null 2>&1 </dev/null & echo $!"
        res = self._sandbox.commands.run(script, cwd=cwd, env=env)
        pid_text = res.stdout.strip().splitlines()[-1] if res.stdout.strip() else "0"
        return int(pid_text) if pid_text.isdigit() else 0

    def kill(self, pid: int, signal: str = "SIGTERM") -> None:
        """Send a POSIX signal to a process inside the sandbox."""
        sig = signal.strip()
        if not _SIGNAL_RE.match(sig):
            raise ValueError(f"Invalid signal: {signal!r}")
        self._sandbox.commands.run(f"kill -s {sig} {int(pid)}")


class Sandbox:
    """
    Compute Sandbox representing an isolated Firecracker, QEMU, or Podman sandbox.
    """

    def __init__(
        self,
        sandbox_id: str,
        host: str,
        api_key: Optional[str] = None,
        timeout: Optional[int] = None,
    ):
        self.id = sandbox_id
        self._host = host.rstrip("/")
        self._api_key = api_key
        self._timeout = timeout
        self.commands = Commands(self)
        self.files = Filesystem(self)
        self.process = ProcessManager(self)

    @classmethod
    def create(
        cls,
        template: Optional[str] = None,
        image: Optional[str] = None,
        image_ref: Optional[str] = None,
        runtime: Optional[str] = None,
        tier: Optional[str] = None,
        vcpus: Optional[int] = None,
        milli_vcpu: Optional[int] = None,
        memory_mb: Optional[int] = None,
        disk_mb: Optional[int] = None,
        name: Optional[str] = None,
        labels: Optional[Dict[str, str]] = None,
        annotations: Optional[Dict[str, str]] = None,
        networks: Optional[List[Dict[str, Any]]] = None,
        api_key: Optional[str] = None,
        host: Optional[str] = None,
        timeout: Optional[int] = 120,
        startup_script: Optional[str] = None,
        poll_interval: float = 0.5,
    ) -> "Sandbox":
        """Provision a declarative Sandbox and wait until status.phase == 'Running'."""
        resolved_host = _resolve_host(host)
        resolved_key = _resolve_api_key(api_key)

        base_res = _tier_resources(tier)
        resolved_milli_vcpu = (
            milli_vcpu
            if milli_vcpu is not None
            else (vcpus * 1000 if vcpus is not None else base_res["milli_vcpu"])
        )
        resolved_memory_mb = memory_mb if memory_mb is not None else base_res["memory_mb"]
        resolved_disk_mb = disk_mb if disk_mb is not None else base_res["disk_mb"]

        resources = {
            "milli_vcpu": resolved_milli_vcpu,
            "memory_mb": resolved_memory_mb,
            "disk_mb": resolved_disk_mb,
        }

        spec: Dict[str, Any] = {
            "desired_state": "Running",
            "runtime": runtime or "firecracker",
            "image_ref": image_ref or image or template or "",
            "resources": {
                "requests": resources,
                "limits": dict(resources),
            },
        }
        if networks:
            spec["networks"] = networks
        if startup_script:
            spec["startup_script"] = startup_script

        payload: Dict[str, Any] = {
            "name": (name or f"sb-{int(time.time() * 1000)}").strip(),
            "spec": spec,
        }
        if labels:
            payload["labels"] = labels
        if annotations:
            payload["annotations"] = annotations

        headers = {"Content-Type": "application/json"}
        if resolved_key:
            headers["Authorization"] = f"Bearer {resolved_key}"
            headers["X-API-Key"] = resolved_key

        req_kwargs: Dict[str, Any] = {}
        if timeout is not None and timeout > 0:
            req_kwargs["timeout"] = timeout

        resp = requests.post(
            f"{resolved_host}/api/v1/sandboxes",
            json=payload,
            headers=headers,
            **req_kwargs,
        )
        if resp.status_code == 401:
            raise AuthenticationError("Authentication failed: invalid or missing API key.")
        if resp.status_code >= 400:
            raise ComputeError(f"Failed to create sandbox: {resp.text}")

        data = resp.json()
        sb_id = data.get("id")
        if not sb_id:
            raise ComputeError(f"Create sandbox response missing id: {data}")

        deadline = time.monotonic() + (timeout if timeout and timeout > 0 else 120)
        try:
            while True:
                status_obj = data.get("status") or {}
                phase = status_obj.get("phase", "")
                if phase == "Running":
                    break
                if phase == "Failed":
                    reason = status_obj.get("message") or status_obj.get("reason") or "unknown error"
                    raise ComputeError(f"Sandbox {sb_id} failed to start: {reason}")
                if time.monotonic() >= deadline:
                    raise ComputeError(
                        f"Timed out waiting for sandbox {sb_id} to reach Running phase (last phase: {phase or 'Pending'})"
                    )
                time.sleep(poll_interval)
                poll_resp = requests.get(
                    f"{resolved_host}/api/v1/sandboxes/{sb_id}",
                    headers=headers,
                    timeout=min(15, max(1, deadline - time.monotonic())),
                )
                if poll_resp.status_code == 401:
                    raise AuthenticationError("Unauthorized: please provide a valid API key.")
                if poll_resp.status_code == 404:
                    raise SandboxNotFoundError(f"Sandbox {sb_id} not found.")
                if poll_resp.status_code >= 400:
                    raise ComputeError(f"Failed polling sandbox {sb_id}: {poll_resp.text}")
                data = poll_resp.json()
        except Exception:
            try:
                requests.delete(
                    f"{resolved_host}/api/v1/sandboxes/{sb_id}",
                    headers=headers,
                    timeout=15,
                )
            except Exception:
                pass
            raise

        return cls(
            sandbox_id=sb_id,
            host=resolved_host,
            api_key=resolved_key,
            timeout=timeout,
        )

    @classmethod
    def connect(
        cls,
        sandbox_id: str,
        host: Optional[str] = None,
        api_key: Optional[str] = None,
        timeout: Optional[int] = None,
    ) -> "Sandbox":
        """Connect to an existing sandbox by ID."""
        return cls(
            sandbox_id=sandbox_id,
            host=_resolve_host(host),
            api_key=_resolve_api_key(api_key),
            timeout=timeout,
        )

    def status(self) -> Dict[str, Any]:
        """Fetch the full Sandbox resource (including status.phase and status.endpoints)."""
        return self._request("GET", f"/api/v1/sandboxes/{self.id}").json()

    def start(self) -> Dict[str, Any]:
        """Request transition to DesiredState=Running."""
        return self._request("POST", f"/api/v1/sandboxes/{self.id}/start").json()

    def stop(self) -> Dict[str, Any]:
        """Request transition to DesiredState=Stopped."""
        return self._request("POST", f"/api/v1/sandboxes/{self.id}/stop").json()

    def pause(self) -> Dict[str, Any]:
        """Request transition to DesiredState=Suspended."""
        return self._request("POST", f"/api/v1/sandboxes/{self.id}/pause").json()

    def resume(self) -> Dict[str, Any]:
        """Resume a suspended sandbox."""
        return self._request("POST", f"/api/v1/sandboxes/{self.id}/resume").json()

    def hibernate(self) -> Dict[str, Any]:
        """Hibernate a running sandbox."""
        return self._request("POST", f"/api/v1/sandboxes/{self.id}/hibernate").json()

    def expose_port(
        self,
        port: int,
        listen_port: Optional[int] = None,
        protocol: str = "tcp",
        public: bool = True,
        name: Optional[str] = None,
    ) -> Dict[str, Any]:
        """Create a declarative L4 PortForward targeting a sandbox port."""
        target_port = int(port)
        resolved_listen = int(listen_port) if listen_port is not None else target_port
        payload = {
            "name": name or f"pf-{self.id}-{target_port}",
            "spec": {
                "sandbox_id": self.id,
                "protocol": protocol,
                "listen_port": resolved_listen,
                "target_port": target_port,
                "public": public,
            },
        }
        return self._request("POST", "/api/v1/port-forwards", json=payload).json()

    def create_ingress(
        self,
        hostname: str,
        target_port: int,
        path_prefix: str = "/",
        tls: bool = False,
        public: bool = True,
        name: Optional[str] = None,
        auth_mode: Optional[str] = None,
    ) -> Dict[str, Any]:
        """Create a declarative L7 IngressRoute targeting a sandbox port."""
        spec: Dict[str, Any] = {
            "sandbox_id": self.id,
            "hostname": hostname,
            "path_prefix": path_prefix,
            "target_port": int(target_port),
            "tls": tls,
            "public": public,
        }
        if auth_mode:
            spec["auth_mode"] = auth_mode
        payload = {
            "name": name or f"ing-{self.id}-{int(target_port)}",
            "spec": spec,
        }
        return self._request("POST", "/api/v1/ingress", json=payload).json()

    def kill(self) -> None:
        """Delete the sandbox and release its resources."""
        self._request("DELETE", f"/api/v1/sandboxes/{self.id}")

    def close(self) -> None:
        """Alias for kill()."""
        self.kill()

    def _request(self, method: str, path: str, **kwargs) -> requests.Response:
        url = f"{self._host}{path}"
        headers = kwargs.pop("headers", {})
        if self._api_key:
            headers["Authorization"] = f"Bearer {self._api_key}"
            headers["X-API-Key"] = self._api_key
        if "timeout" not in kwargs and self._timeout is not None:
            kwargs["timeout"] = self._timeout

        resp = requests.request(method, url, headers=headers, **kwargs)
        if resp.status_code == 401:
            raise AuthenticationError("Unauthorized: please provide a valid API key.")
        if resp.status_code == 404:
            sandbox_prefix = f"/api/v1/sandboxes/{self.id}"
            clean_path = path.rstrip("/")
            is_sandbox_path = clean_path == sandbox_prefix or clean_path.startswith(
                sandbox_prefix + "/"
            )
            api_code = ""
            try:
                body = resp.json()
                if isinstance(body, dict):
                    api_code = str(body.get("code", "")).lower()
            except ValueError:
                pass
            if is_sandbox_path or api_code == "not_found":
                raise SandboxNotFoundError(f"Sandbox {self.id} not found.")
            raise ComputeError(f"Compute API error (404): {resp.text}")
        if resp.status_code >= 400:
            raise ComputeError(f"Compute API error ({resp.status_code}): {resp.text}")
        return resp

    def __enter__(self) -> "Sandbox":
        return self

    def __exit__(self, exc_type, exc_val, exc_tb):
        self.kill()
