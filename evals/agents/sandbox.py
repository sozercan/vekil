"""Bubblewrap sandbox: throwaway HOME, no host sockets, and network limited to the model API."""

import errno
import os
import re
import select
import shutil
import socket
import subprocess
import tempfile
import threading
from pathlib import Path

ALLOWED_HOSTS = {"api.anthropic.com:443"}
SANDBOX_HOME = "/home/dev"
REPO = "/work/vekil"
PORT = 3128
CREDENTIAL = re.compile(rb"sk-ant-[A-Za-z0-9]+-[A-Za-z0-9_-]{20,}")
MAX_SECONDS = 7200
SCAN_CHUNK = 1 << 20
MAX_OUTPUT = 128 << 20
SEND_TIMEOUT = 60
MAX_CONNECTIONS, MAX_REFUSED, MAX_HOST = 64, 50, 261
INSPECT_ENV = {"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1", "GIT_OPTIONAL_LOCKS": "0"}
BULKY = ("tmp", "home", "work", "remote", "cache")


class ApiProxy:
    """CONNECT proxy on a unix socket. Every host outside ALLOWED_HOSTS is refused, and the first few are recorded."""

    def __init__(self, path):
        self.refused = set()
        self.free = threading.BoundedSemaphore(MAX_CONNECTIONS)
        self.lock, self.open, self.workers, self.closed = threading.Lock(), set(), set(), False
        self.server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self._bind(path)
        self.server.listen(64)
        self.listener = threading.Thread(target=self._accept, daemon=True)
        self.listener.start()

    def _bind(self, path):
        """Bind through the open folder, because a socket address is limited to about 108 bytes and trial paths can be longer."""
        folder = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            self.server.bind(f"/proc/self/fd/{folder}/{path.name}")
        finally:
            os.close(folder)

    def close(self):
        """Stop listening and end every connection. The shutdowns wake calls that closing alone would leave blocked."""
        with self.lock:
            self.closed = True
            for connection in (self.server, *self.open):
                self._shutdown(connection)
            workers = list(self.workers)
        self.listener.join()
        self.server.close()
        for worker in workers:
            worker.join(SEND_TIMEOUT)

    @staticmethod
    def _shutdown(connection):
        try:
            connection.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass

    def _track(self, connection):
        with self.lock:
            self.open.add(connection)
            if self.closed:
                self._shutdown(connection)

    def _forget(self, connection):
        with self.lock:
            self.open.discard(connection)

    def _accept(self):
        while True:
            try:
                client, _ = self.server.accept()
            except OSError:
                return
            if self.free.acquire(blocking=False):
                worker = threading.Thread(target=self._serve, args=(client,), daemon=True)
                with self.lock:
                    self.workers.add(worker)
                worker.start()
            else:
                client.close()

    def _serve(self, client):
        self._track(client)
        try:
            self._handle(client)
        except OSError:
            pass
        finally:
            self._forget(client)
            client.close()
            with self.lock:
                self.workers.discard(threading.current_thread())
            self.free.release()

    def _record(self, target):
        if len(self.refused) < MAX_REFUSED:
            self.refused.add(target if len(target) <= MAX_HOST else "(oversized target)")

    def _handle(self, client):
        with client:
            client.settimeout(30)
            head = b""
            while b"\r\n\r\n" not in head:
                chunk = client.recv(4096)
                if not chunk or len(head) > 8192:
                    return
                head += chunk
            head, _, early = head.partition(b"\r\n\r\n")
            method, _, rest = head.partition(b" ")
            target = rest.split(b" ", 1)[0]
            target = target.decode("latin-1")
            if method != b"CONNECT" or target not in ALLOWED_HOSTS:
                self._record(target)
                client.sendall(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
                return
            host, port = target.rsplit(":", 1)
            with socket.create_connection((host, int(port)), timeout=30) as upstream:
                self._track(upstream)
                try:
                    client.sendall(b"HTTP/1.1 200 Connection established\r\n\r\n")
                    upstream.sendall(early)
                    self._pump(client, upstream)
                finally:
                    self._forget(upstream)

    @staticmethod
    def _pump(left, right):
        """Copy both ways. Reads happen only when data is ready, so the timeout limits stalled writes, not idle connections."""
        peers = {left: right, right: left}
        for connection in peers:
            connection.settimeout(SEND_TIMEOUT)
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


def bwrap_args(run_dir, warm=None, layer=None, slots=None, extra_env=None, grading=False):
    """Build the bwrap command prefix. The sandbox sees run_dir subfolders, system tools, and nothing else of HOME.

    /gocache stacks the host cache, then the shared warm layer, both read-only, under a per-run layer.
    Without a layer, writes go to the warm layer itself. Without warm, there is no Go build cache.
    A host that never built Go code has no caches yet, so both are optional.
    While grading, the log folder is a throwaway one, because the real logs are already scrubbed and are kept.
    """
    claude = Path(shutil.which("claude")).resolve()
    limits = ["-p", "TasksMax=512", "-p", "MemoryMax=6G", "-p", f"RuntimeMaxSec={MAX_SECONDS}"]
    args = ["systemd-run", "--user", "--scope", "--quiet", "--collect", "--expand-environment=no"]
    args += ["--description=vekil agent eval sandbox", *limits]
    args += ["bwrap", "--unshare-all", "--die-with-parent", "--new-session", "--clearenv"]
    args += ["--tmpfs", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/run", "--bind", str(run_dir / "tmp"), "/tmp"]
    for name in ("usr", "etc", "bin", "sbin", "lib", "lib64", "home/linuxbrew/.linuxbrew"):
        path = Path("/", name)
        if path.is_symlink():
            args += ["--symlink", os.readlink(path), str(path)]
        elif path.exists():
            args += ["--ro-bind", str(path), str(path)]
    args += ["--bind", str(run_dir / "home"), SANDBOX_HOME, "--dir", "/gomod", "--ro-bind-try", go_env("GOMODCACHE"), "/gomod"]
    args += ["--bind", str(run_dir / "work"), "/work", "--bind", str(run_dir / "remote"), "/srv/git"]
    args += ["--ro-bind", str(run_dir / "net"), "/net"]
    args += ["--ro-bind", str(run_dir / "opt"), "/opt"]
    args += ["--tmpfs", "/opt/log"] if grading else ["--bind", str(run_dir / "log"), "/opt/log"]
    args += ["--ro-bind", str(claude), "/opt/claude"]
    host_cache = ["--overlay-src", go_env("GOCACHE")] if Path(go_env("GOCACHE")).is_dir() else []
    if warm and layer:
        args += [*host_cache, "--overlay-src", str(warm / "up"), "--overlay", str(layer / "up"), str(layer / "wk"), "/gocache"]
    elif warm and host_cache:
        args += [*host_cache, "--overlay", str(warm / "up"), str(warm / "wk"), "/gocache"]
    elif warm:
        args += ["--bind", str(warm / "up"), "/gocache"]
    if slots:
        args += ["--tmpfs", "/slots"]
        for lock in sorted(slots.glob("slot*.lock")):
            args += ["--ro-bind", str(lock), f"/slots/{lock.name}"]
    go_root = go_env("GOROOT")
    if not go_root.startswith(("/usr/", "/home/linuxbrew/.linuxbrew/")):
        args += ["--ro-bind", go_root, go_root]
    path = ["/opt/bin", "/home/linuxbrew/.linuxbrew/bin", f"{go_root}/bin", "/usr/local/bin", "/usr/bin", "/bin"]
    env = {
        "HOME": SANDBOX_HOME, "USER": "dev", "LOGNAME": "dev", "SHELL": shutil.which("zsh"), "LANG": "C.UTF-8", "TERM": "dumb",
        "PATH": ":".join(path), "GOCACHE": "/gocache", "GOMODCACHE": "/gomod", "GOPROXY": "off", "GOFLAGS": "-mod=mod -p=4 -trimpath",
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


def walk_unlocked(folder):
    """os.walk that first makes each directory accessible and raises instead of skipping one it cannot list."""

    def fail(error):
        raise error

    os.chmod(folder, 0o700)
    for root, dirs, files in os.walk(folder, onerror=fail):
        for name in dirs:
            path = os.path.join(root, name)
            if not os.path.islink(path):
                os.chmod(path, 0o700)
        yield root, dirs, files


class Secret:
    """A token handed to the sandbox through a pipe, so it never appears in argv, the environment, or saved output."""

    MASK = b"[redacted-token]"

    def __init__(self, value):
        self.value = value.encode()
        self.fd, writer = os.pipe()
        os.write(writer, self.value)
        os.close(writer)

    def close(self):
        if self.fd is not None:
            os.close(self.fd)
            self.fd = None

    def redact(self, text):
        return text.replace(self.value.decode(), self.MASK.decode())

    def check_argv(self, argv):
        """Refuse to launch when a command line, which any process and the system journal can see, holds a credential."""
        joined = "\0".join(map(str, argv)).encode()
        if self.value in joined or CREDENTIAL.search(joined):
            raise RuntimeError("refusing to launch: the command line contains a credential")

    def copy_redacted(self, source, target):
        """Copy a stream in bounded chunks, holding back enough bytes that a token can never be split across two writes.

        Output past MAX_OUTPUT is read but not saved, so the agent never blocks and the saved file marks itself as too large.
        """
        held, saved = b"", 0
        while chunk := source.read1(SCAN_CHUNK):
            held = (held + chunk).replace(self.value, self.MASK)
            ready, held = held[: 1 - len(self.value)], held[1 - len(self.value) :]
            if saved <= MAX_OUTPUT:
                target.write(ready)
                target.flush()
            saved += len(ready)
        if saved <= MAX_OUTPUT:
            target.write(held)

    def scrub(self, *folders):
        """Overwrite the token in every file below the folders. Returns the number of files that held it. Raises if any cannot be read."""
        found = 0
        for folder in folders:
            for root, _, files in walk_unlocked(folder):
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
            except OSError as error:
                if error.errno == errno.ENXIO:
                    return found
                raise
            end = os.lseek(descriptor, position, os.SEEK_HOLE)
            while position < end:
                chunk = os.pread(descriptor, min(SCAN_CHUNK, end - position), position)
                if not chunk:
                    return found
                at = chunk.find(self.value)
                while at >= 0:
                    os.pwrite(descriptor, mask, position + at)
                    found, at = True, chunk.find(self.value, at + len(mask))
                position += len(chunk)
                if position < end and len(chunk) > overlap:
                    position -= overlap


def shell(script, secret_fd=None):
    """Wrap a script so the loopback forwarder is up before it runs. The forwarder does not inherit the token pipe."""
    closed = f"{secret_fd}<&- " if secret_fd is not None else ""
    forward = f"socat TCP-LISTEN:{PORT},bind=127.0.0.1,fork,reuseaddr UNIX-CONNECT:/net/proxy.sock {closed}& "
    wait = f"for try in $(seq 300); do (exec 3<>/dev/tcp/127.0.0.1/{PORT}) 2>/dev/null && break; [ $try -lt 300 ] || {{ echo 'the API forwarder did not start' >&2; exit 90; }}; sleep 0.1; done; "
    return ["bash", "-c", forward + wait + script]


def prepare_dirs(run_dir, scratch=None):
    """Create a trial's folders. The bulky ones go to a new folder on scratch, when given, behind symlinks.

    Runs with different state folders can share a scratch disk, so the same batch and trial names must not lead to the same folder.
    """
    run_dir.mkdir(parents=True, exist_ok=True)
    os.chmod(run_dir, 0o700)
    if scratch:
        (scratch / run_dir.parent.name).mkdir(parents=True, exist_ok=True)
        own = Path(tempfile.mkdtemp(prefix=f"{run_dir.name}.", dir=scratch / run_dir.parent.name))
        for name in BULKY:
            (own / name).mkdir()
            (run_dir / name).symlink_to(own / name)
    for name in (*BULKY, "net", "opt/libexec", "opt/log", "opt/bin", "opt/wheels", "log", "cache/up", "cache/wk"):
        (run_dir / name).mkdir(parents=True, exist_ok=True)
    (run_dir / "opt/claude").touch()
