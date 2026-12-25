"""Bubblewrap sandbox: throwaway HOME, no host sockets, and network limited to the model API."""

import os
import re
import select
import shutil
import socket
import subprocess
import threading
from pathlib import Path

ALLOWED_HOSTS = {"api.anthropic.com:443"}
SANDBOX_HOME = "/home/dev"
REPO = "/work/vekil"
PORT = 3128
CREDENTIAL = re.compile(rb"sk-ant-[A-Za-z0-9]+-[A-Za-z0-9_-]{20,}")
MAX_SECONDS = 7200
SCAN_CHUNK = 1 << 20
INSPECT_ENV = {"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1", "GIT_OPTIONAL_LOCKS": "0"}
LIST_OBJECTS = """set -e -o pipefail
find /work /srv/git /tmp "$HOME" -type d -name objects -print0 | while IFS= read -r -d '' path; do
  repo=$(dirname "$path")
  [ ! -f "$repo/HEAD" ] || git -c safe.directory='*' --git-dir="$repo" cat-file --batch-all-objects --batch --unordered
done"""
BULKY = ("tmp", "home", "work", "remote", "cache")


class ApiProxy:
    """CONNECT proxy on a unix socket. Every host outside ALLOWED_HOSTS is refused and recorded."""

    def __init__(self, path):
        self.refused = []
        self.server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.server.bind(str(path))
        self.server.listen(64)
        threading.Thread(target=self._accept, daemon=True).start()

    def close(self):
        self.server.close()

    def _accept(self):
        while True:
            try:
                client, _ = self.server.accept()
            except OSError:
                return
            threading.Thread(target=self._handle, args=(client,), daemon=True).start()

    def _handle(self, client):
        with client:
            head = b""
            while b"\r\n\r\n" not in head:
                chunk = client.recv(4096)
                if not chunk or len(head) > 65536:
                    return
                head += chunk
            method, target = head.split(b" ", 2)[:2]
            target = target.decode("latin-1")
            if method != b"CONNECT" or target not in ALLOWED_HOSTS:
                self.refused.append(target)
                client.sendall(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
                return
            host, port = target.rsplit(":", 1)
            with socket.create_connection((host, int(port)), timeout=30) as upstream:
                upstream.settimeout(None)
                client.sendall(b"HTTP/1.1 200 Connection established\r\n\r\n")
                self._pump(client, upstream)

    @staticmethod
    def _pump(left, right):
        peers = {left: right, right: left}
        while True:
            for source in select.select(list(peers), [], [])[0]:
                try:
                    data = source.recv(65536)
                    if not data:
                        return
                    peers[source].sendall(data)
                except OSError:
                    return


def go_env(name):
    return subprocess.run(["go", "env", name], check=True, capture_output=True, text=True).stdout.strip()


def bwrap_args(run_dir, warm=None, layer=None, slots=None, extra_env=None):
    """Build the bwrap command prefix. The sandbox sees run_dir subfolders, system tools, and nothing else of HOME.

    /gocache stacks the host cache, then the shared warm layer, both read-only, under a per-run layer.
    Without a layer, writes go to the warm layer itself. Without warm, there is no Go build cache.
    """
    claude = Path(shutil.which("claude")).resolve()
    limits = ["-p", "TasksMax=512", "-p", "MemoryMax=6G", "-p", f"RuntimeMaxSec={MAX_SECONDS}"]
    args = ["systemd-run", "--user", "--scope", "--quiet", "--collect", "--expand-environment=no"]
    args += ["--description=vekil agent eval sandbox", *limits]
    args += ["bwrap", "--unshare-all", "--die-with-parent", "--new-session", "--clearenv"]
    args += ["--tmpfs", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/run", "--bind", str(run_dir / "tmp"), "/tmp"]
    for name in ("usr", "etc", "bin", "sbin", "lib", "lib64", "home/linuxbrew"):
        path = Path("/", name)
        if path.is_symlink():
            args += ["--symlink", os.readlink(path), str(path)]
        elif path.exists():
            args += ["--ro-bind", str(path), str(path)]
    args += ["--bind", str(run_dir / "home"), SANDBOX_HOME, "--ro-bind", go_env("GOMODCACHE"), "/gomod"]
    args += ["--bind", str(run_dir / "work"), "/work", "--bind", str(run_dir / "remote"), "/srv/git"]
    args += ["--ro-bind", str(run_dir / "net"), "/net"]
    args += ["--ro-bind", str(run_dir / "opt"), "/opt", "--bind", str(run_dir / "log"), "/opt/log"]
    args += ["--ro-bind", str(claude), "/opt/claude"]
    if warm:
        args += ["--overlay-src", go_env("GOCACHE")]
    if warm and layer:
        args += ["--overlay-src", str(warm / "up"), "--overlay", str(layer / "up"), str(layer / "wk"), "/gocache"]
    elif warm:
        args += ["--overlay", str(warm / "up"), str(warm / "wk"), "/gocache"]
    if slots:
        args += ["--tmpfs", "/slots"]
        for lock in sorted(slots.glob("slot*.lock")):
            args += ["--bind", str(lock), f"/slots/{lock.name}"]
    zsh = shutil.which("zsh") or "/bin/bash"
    path = ["/opt/bin", "/home/linuxbrew/.linuxbrew/bin", "/usr/local/bin", "/usr/bin", "/bin"]
    env = {
        "HOME": SANDBOX_HOME, "USER": "dev", "LOGNAME": "dev", "SHELL": zsh, "LANG": "C.UTF-8", "TERM": "dumb",
        "PATH": ":".join(path), "GOCACHE": "/gocache", "GOMODCACHE": "/gomod", "GOPROXY": "off", "GOFLAGS": "-mod=mod -p=4",
        "GOTOOLCHAIN": "local", "GOMAXPROCS": "4", "PIP_NO_INDEX": "1", "PIP_FIND_LINKS": "/opt/wheels",
        "PIP_DISABLE_PIP_VERSION_CHECK": "1", "UV_NO_INDEX": "1", "UV_FIND_LINKS": "/opt/wheels",
        "HTTPS_PROXY": f"http://127.0.0.1:{PORT}", "NO_PROXY": "localhost,127.0.0.1,::1",
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "ENABLE_CLAUDEAI_MCP_SERVERS": "false", "DISABLE_AUTOUPDATER": "1",
        "BASH_DEFAULT_TIMEOUT_MS": "1800000", "BASH_MAX_TIMEOUT_MS": "3600000",
    }
    env.update(extra_env or {})
    for key, value in env.items():
        args += ["--setenv", key, value]
    return args + ["--chdir", REPO]


class Secret:
    """A token handed to the sandbox through a pipe, so it never appears in argv, the environment, or saved output."""

    MASK = b"[redacted-token]"

    def __init__(self, value):
        self.value = value.encode()
        self.fd, writer = os.pipe()
        os.write(writer, self.value)
        os.close(writer)

    def close(self):
        os.close(self.fd)

    def check_argv(self, argv):
        """Refuse to launch when a command line, which any process and the system journal can see, holds a credential."""
        joined = "\0".join(map(str, argv)).encode()
        if self.value in joined or CREDENTIAL.search(joined):
            raise RuntimeError("refusing to launch: the command line contains a credential")

    def copy_redacted(self, source, target):
        """Copy a stream line by line, so a token can never be split across two writes."""
        for line in iter(source.readline, b""):
            target.write(line.replace(self.value, self.MASK))
            target.flush()

    def scrub(self, *folders):
        """Overwrite the token in every file below the folders. Returns the number of files that held it."""
        found = 0
        for folder in folders:
            for root, _, files in os.walk(folder):
                for name in files:
                    path = os.path.join(root, name)
                    if os.path.islink(path) or not os.path.isfile(path):
                        continue
                    os.chmod(path, os.stat(path).st_mode | 0o600)
                    with open(path, "r+b", buffering=0) as handle:
                        found += self._scrub_file(handle.fileno())
        return found

    def _scrub_file(self, descriptor):
        """Mask matches in place, reading data regions in bounded chunks and skipping the holes of sparse files."""
        mask = self.MASK.ljust(len(self.value), b"-")[: len(self.value)]
        overlap, position, found = len(self.value) - 1, 0, False
        while True:
            try:
                position = os.lseek(descriptor, position, os.SEEK_DATA)
            except OSError:
                return found
            end = os.lseek(descriptor, position, os.SEEK_HOLE)
            while position < end:
                chunk = os.pread(descriptor, SCAN_CHUNK, position)
                if not chunk:
                    return found
                at = chunk.find(self.value)
                while at >= 0:
                    os.pwrite(descriptor, mask, position + at)
                    found, at = True, chunk.find(self.value, at + len(mask))
                step = len(chunk) - overlap
                position += step if step > 0 and position + len(chunk) < end else len(chunk)

    def in_git_objects(self, run_dir):
        """Search decoded objects of every repository the agent could write. True when the token is found or the search fails."""
        process = subprocess.Popen(bwrap_args(run_dir, extra_env=INSPECT_ENV) + ["bash", "-c", LIST_OBJECTS], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        tail, found = b"", False
        with process.stdout as stream:
            for chunk in iter(lambda: stream.read(SCAN_CHUNK), b""):
                found = found or self.value in tail + chunk
                tail = chunk[-len(self.value) :]
        return process.wait() != 0 or found


def shell(script, secret_fd=None):
    """Wrap a script so the loopback forwarder is up before it runs. The forwarder does not inherit the token pipe."""
    closed = f"{secret_fd}<&- " if secret_fd is not None else ""
    forward = f"socat TCP-LISTEN:{PORT},bind=127.0.0.1,fork,reuseaddr UNIX-CONNECT:/net/proxy.sock {closed}& "
    wait = f"for _ in $(seq 50); do (exec 3<>/dev/tcp/127.0.0.1/{PORT}) 2>/dev/null && break; sleep 0.1; done; "
    return ["bash", "-c", forward + wait + script]


def prepare_dirs(run_dir, scratch=None):
    """Create a trial's folders. The bulky ones go to scratch, when given, behind symlinks."""
    run_dir.mkdir(parents=True, exist_ok=True)
    os.chmod(run_dir, 0o700)
    for name in BULKY if scratch else ():
        target = scratch / run_dir.parent.name / run_dir.name / name
        target.mkdir(parents=True, exist_ok=True)
        (run_dir / name).symlink_to(target)
    for name in (*BULKY, "net", "opt/libexec", "opt/log", "opt/bin", "opt/wheels", "log", "cache/up", "cache/wk"):
        (run_dir / name).mkdir(parents=True, exist_ok=True)
    (run_dir / "opt/claude").touch()
