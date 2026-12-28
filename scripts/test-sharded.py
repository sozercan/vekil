#!/usr/bin/env python3
"""Run the Go suite with the proxy package split across worker processes."""

import argparse
import os
import queue
import re
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SHARDED_PACKAGE = "./proxy"


def parse_args():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--race", action="store_true", help="enable the race detector")
    parser.add_argument("--workers", type=int, help="concurrent proxy test processes")
    parser.add_argument("--chunk-size", type=int, help="tests per process")
    parser.add_argument("--run", metavar="REGEX", help="run only top-level tests matching REGEX")
    parser.add_argument("--ram-tmp", action="store_true", help="use /dev/shm for test files when available")
    parser.add_argument("--timeout", default="10m", help="go test timeout for each process")
    args = parser.parse_args()
    if args.workers is None:
        cpus = os.cpu_count() or 1
        args.workers = cpus * 2 if args.race else max(12, cpus)
    if args.chunk_size is None:
        args.chunk_size = 6 if args.race else 24
    if args.workers < 1 or args.chunk_size < 1:
        parser.error("--workers and --chunk-size must be at least 1")
    if args.run and "/" in args.run:
        parser.error("--run matches top-level names; use go test -run for subtests")
    return args


def list_tests(binary, cwd, env, pattern):
    listed = subprocess.run(
        [binary, "-test.list", pattern], cwd=cwd, env=env, check=True, capture_output=True, text=True
    ).stdout.split()
    return [name for name in listed if re.match(r"(Test|Example|Fuzz)", name)]


def run_chunk(binary, cwd, env, names, timeout):
    pattern = "^(" + "|".join(map(re.escape, names)) + ")$"
    result = subprocess.run(
        [binary, "-test.paniconexit0", "-test.run", pattern, "-test.v", f"-test.timeout={timeout}"],
        cwd=cwd,
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        errors="replace",
    )
    started = set(re.findall(r"^=== RUN\s+([^/\s]+)$", result.stdout, re.MULTILINE))
    missing = [name for name in names if name not in started]
    return result.returncode, result.stdout, missing


def run_sharded(binary, cwd, env, names, args):
    pending = queue.SimpleQueue()
    for start in range(0, len(names), args.chunk_size):
        pending.put(names[start : start + args.chunk_size])
    failures = []
    lock = threading.Lock()

    def work():
        while True:
            try:
                chunk = pending.get_nowait()
            except queue.Empty:
                return
            try:
                code, output, missing = run_chunk(binary, cwd, env, chunk, args.timeout)
            except Exception as error:
                code, output, missing = 1, f"could not run test process: {error}\n", chunk
            if code or missing:
                with lock:
                    failures.append((chunk, code, output, missing))

    workers = [threading.Thread(target=work) for _ in range(args.workers)]
    for worker in workers:
        worker.start()
    for worker in workers:
        worker.join()
    return failures


def main():
    args = parse_args()
    env = os.environ.copy()
    flags = ["-race"] if args.race else []
    run_flags = ["-run", args.run] if args.run else []
    ram = "/dev/shm" if args.ram_tmp and os.access("/dev/shm", os.W_OK | os.X_OK) else None

    listed = subprocess.run(["go", "list", "./..."], cwd=ROOT, check=True, capture_output=True, text=True)
    module = subprocess.run(["go", "list", "-m"], cwd=ROOT, check=True, capture_output=True, text=True).stdout.strip()
    sharded = module + SHARDED_PACKAGE.removeprefix(".")
    others = [package for package in listed.stdout.split() if package != sharded]

    with tempfile.TemporaryDirectory(prefix="vekil-test-") as build_dir:
        binary = str(Path(build_dir) / ("proxy.test.exe" if os.name == "nt" else "proxy.test"))
        subprocess.run(["go", "test", *flags, "-c", "-ldflags=-s -w", "-o", binary, SHARDED_PACKAGE], cwd=ROOT, env=env, check=True)
        with tempfile.TemporaryDirectory(prefix="vekil-test-", dir=ram) as temp_dir:
            proxy_env = {**env, "TMPDIR": temp_dir} if ram else env.copy()
            if not args.race:
                proxy_env.setdefault("GOMAXPROCS", "2")
            cwd = ROOT / SHARDED_PACKAGE
            names = list_tests(binary, cwd, proxy_env, args.run or ".")
            if not names and not args.run:
                sys.exit(f"no tests found in {sharded}")
            others_process = subprocess.Popen(
                ["go", "test", *flags, *run_flags, "-count=1", f"-timeout={args.timeout}", *others], cwd=ROOT, env=env
            )
            started = time.monotonic()
            failures = run_sharded(binary, cwd, proxy_env, names, args)
            elapsed = time.monotonic() - started
            others_code = others_process.wait()

    for chunk, code, output, missing in failures:
        print(f"--- shard exited {code}: {' '.join(chunk)}")
        print(output, end="" if output.endswith("\n") else "\n")
        if missing:
            print(f"tests that never started: {' '.join(missing)}")
    status = "FAIL" if failures else "ok"
    empty = "" if names else " [no tests to run]"
    print(f"{status}\t{sharded}\t{elapsed:.3f}s ({len(names)} tests, {args.workers} workers){empty}")
    return 1 if failures or others_code else 0


if __name__ == "__main__":
    sys.exit(main())
