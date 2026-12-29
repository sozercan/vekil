#!/usr/bin/env python3
"""Run agent evals: real Claude Code sessions against a throwaway copy of this repository. See docs/agent-evals.md."""

import argparse
import concurrent.futures
import contextlib
import fcntl
import hashlib
import importlib.util
import json
import os
import py_compile
import random
import re
import shutil
import signal
import stat
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import traceback
import tomllib
from collections import defaultdict
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent
sys.path.insert(0, str(HERE))
sys.dont_write_bytecode = True

import checks
import sandbox

MAX_AGENT_OUTPUT = 16 << 20
POLL_SECONDS = 5
MIN_TOKEN_SECONDS = 1500
GIT_NO, GIT_FAILED = 97, 98
LOCK = ".lock"
WHEELS, GO_LAYER, CHECK_PREFIX = "wheels", "go-cache-layer", "check-"
OWN_FOLDERS = (WHEELS, GO_LAYER, GO_LAYER + LOCK)
FINISHED = ("completed", "failed", "killed", "stopped")
BACKGROUND = re.compile(r"(?:running in background with ID: |moved to the background \(ID: )(\w+)")
TASK_FIELD = re.compile(r"<(task[-_]id|status|exit_code|summary)>(.*?)</\1>", re.S)
EXIT_CODE = re.compile(r"exit code (\d+)")
REQUIRED_TOOLS = ("bwrap", "claude", "git", "go", "jq", "socat", "systemd-run", "zsh")
AGENT_LOGS = ("gh.jsonl", "autoreview.jsonl")
HIDDEN_PATHS = ["evals", "docs/agent-evals.md", "proxy/*_test.go"]
SMOKE_TEST = 'package proxy\n\nimport "testing"\n\nfunc TestPackageBuilds(t *testing.T) {}\n'
GITHUB_URL = "git@github.com:sozercan/vekil.git"
GIT_IDENTITY = {
    "GIT_AUTHOR_NAME": "Dev", "GIT_AUTHOR_EMAIL": "dev@example.com",
    "GIT_COMMITTER_NAME": "Dev", "GIT_COMMITTER_EMAIL": "dev@example.com", "GIT_CONFIG_GLOBAL": "/dev/null",
}


SLOTS = Path(os.environ["EVAL_SLOT_DIR"]).resolve() if os.environ.get("EVAL_SLOT_DIR") else None

SCRATCH = Path(os.environ["EVAL_SCRATCH_DIR"]).resolve() / "vekil-agent-evals" if os.environ.get("EVAL_SCRATCH_DIR") else None


def results_root():
    base = Path(os.environ.get("XDG_STATE_HOME", Path.home() / ".local/state"))
    return base.resolve() / "vekil-agent-evals"


def make_private(folder):
    """Create a folder only this user can open, or tighten an existing one. Everything below it is then out of reach for others."""
    folder.parent.mkdir(parents=True, exist_ok=True)
    try:
        folder.mkdir(mode=0o700)
    except FileExistsError:
        pass
    found = folder.lstat()
    if not stat.S_ISDIR(found.st_mode) or found.st_uid != os.getuid():
        raise SystemExit(f"{folder} must be a folder that you own")
    folder.chmod(0o700)


def run(cmd, cwd=None, env=None, check=True, **kwargs):
    merged = {**os.environ, **(env or {})}
    result = subprocess.run(cmd, cwd=cwd, env=merged, capture_output=True, text=True, **kwargs)
    if check and result.returncode:
        raise RuntimeError(f"{cmd} failed ({result.returncode}):\n{result.stdout[-2000:]}\n{result.stderr[-2000:]}")
    return result


def load_cases(names, split):
    cases = []
    for path in sorted((HERE / "cases").glob("*/case.toml")):
        case = tomllib.loads(path.read_text())
        case["id"], case["dir"] = path.parent.name, path.parent
        if (not names or case["id"] in names or case["family"] in names) and split in ("all", case["split"]):
            cases.append(case)
    unknown = set(names or []) - {case["id"] for case in cases} - {case["family"] for case in cases}
    if unknown:
        sys.exit(f"no such case or family in split {split!r}: {', '.join(sorted(unknown))}")
    return cases


def outside_links(folder):
    """Links that lead out of a folder. The runner edits and deletes inside its copies, so such a link would reach the original files."""
    top = folder.resolve()
    links = [path for path in top.rglob("*") if path.is_symlink()]
    return [path for path in links if os.path.isabs(os.readlink(path)) or not path.resolve().is_relative_to(top)]


def export_source(source, dest):
    """Copy the project under test. 'worktree' includes uncommitted files; anything else is a git revision.

    Git keeps listing the tracked files of a folder that a link has replaced. They are gone from the working tree, and copying
    them would write through the link, so they are skipped.
    """
    dest.mkdir(parents=True)
    if source == "worktree":
        listed = run(["git", "ls-files", "-co", "--exclude-standard", "-z"], cwd=ROOT).stdout.split("\0")
        for name in filter(None, listed):
            origin, target = ROOT / name, dest / name
            replaced = any((ROOT / folder).is_symlink() for folder in Path(name).parents)
            if replaced or not os.path.lexists(origin):
                continue
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(origin, target, follow_symlinks=False)
    else:
        archive = subprocess.Popen(["git", "archive", source], cwd=ROOT, stdout=subprocess.PIPE)
        with archive.stdout as stream, tarfile.open(fileobj=stream, mode="r|") as tar:
            tar.extractall(dest, filter="tar")
        if archive.wait():
            sys.exit(f"cannot export revision {source!r}")
    escaping = outside_links(dest)
    if escaping:
        names = ", ".join(str(path.relative_to(dest.resolve())) for path in escaping)
        sys.exit(f"the source has links that lead outside it, which a throwaway copy cannot contain: {names}")
    for pattern in HIDDEN_PATHS:
        for path in dest.glob(pattern):
            shutil.rmtree(path) if path.is_dir() else path.unlink()
    index = dest / "docs/README.md"
    if index.exists():
        index.write_text("".join(line for line in index.read_text().splitlines(True) if "agent-evals.md" not in line))
    (dest / "proxy/build_test.go").write_text(SMOKE_TEST)


def warm_layer():
    layer = (SCRATCH or results_root()) / GO_LAYER
    for name in ("up", "wk"):
        (layer / name).mkdir(parents=True, exist_ok=True)
    return layer


def warm_cache(tree, batch, slots):
    """Compile once at the sandbox path so runs reuse one shared cache layer instead of building their own.

    Modules are downloaded on the host first, because the sandbox has no network for them.
    """
    work = batch / "warm"
    sandbox.prepare_dirs(work, SCRATCH)
    install_stubs(work)
    shutil.copytree(tree, work / "work/vekil", symlinks=True)
    run(["go", "mod", "download"], cwd=work / "work/vekil")
    script = "go build ./... && go vet ./... && go test -count=1 -run '^$' ./... >/dev/null"
    with locked(warm_layer().parent / (GO_LAYER + LOCK)):
        run(sandbox.bwrap_args(work, warm_layer(), slots=slots) + ["bash", "-c", script])
    remove_trial(work)


def wheel_key(requirements):
    return hashlib.sha256(requirements.read_bytes() + sys.version.encode()).hexdigest()[:16]


def wheel_cache(requirements):
    """Wheels for offline installs, kept per version of the pinned requirements and per Python version."""
    folder = results_root() / WHEELS / wheel_key(requirements)
    folder.parent.mkdir(exist_ok=True)
    with locked(folder.parent / LOCK):
        if not folder.exists():
            with tempfile.TemporaryDirectory(dir=folder.parent) as building:
                built = Path(building) / "wheels"
                built.mkdir()
                run([sys.executable, "-m", "pip", "wheel", "-q", "-w", str(built), "-r", str(requirements)])
                built.rename(folder)
    return folder


def install_stubs(run_dir):
    for path in (HERE / "stubs/bin").iterdir():
        shutil.copy2(path, run_dir / "opt/bin" / path.name)
    for name in ("go", "make", "golangci-lint"):
        os.symlink("heavy", run_dir / "opt/bin" / name)


def remove(path):
    """Delete a path without following any symlink, since agents can write below it. Raises if anything is left.

    The system tools walk relative to open folders, so they also handle nesting beyond PATH_MAX or the open file limit.
    """
    if path.is_symlink() or path.is_file():
        path.unlink()
    elif path.exists():
        for command in (["chmod", "-R", "u+rwx"], ["rm", "-rf"]):
            subprocess.run([shutil.which(command[0], path="/usr/bin:/bin"), *command[1:], "--", path], capture_output=True)
        if os.path.lexists(path):
            raise RuntimeError(f"could not delete {path}, which may hold a credential")


def remove_bulky(run_dir, names=sandbox.BULKY):
    """Delete a trial's bulky folders, including the scratch folders that the runner linked. One failure never skips the rest.

    The links are the runner's own, because an agent can write inside these folders but not replace them. They are followed
    wherever they point, so a batch resumed with another scratch disk still cleans up the first one.
    """
    failures = []
    for name in names:
        link = run_dir / name
        paths = [link]
        if link.is_symlink():
            target = Path(os.readlink(link))
            own = target.parent.name.rpartition(".")[0] == run_dir.name
            if own and (*target.parts[-4:-2], target.name) == ("vekil-agent-evals", run_dir.parent.name, name):
                paths = [target, link]
                if not target.parent.exists():
                    print(f"warning: {target} is out of reach; if that disk still exists, delete the folder yourself", file=sys.stderr)
        for path in paths:
            try:
                remove(path)
            except (OSError, RuntimeError) as error:
                failures.append(error)
        if len(paths) == 2 and paths[0].parent.exists() and not any(paths[0].parent.iterdir()):
            paths[0].parent.rmdir()
    if failures:
        raise failures[0]


def remove_trial(run_dir):
    remove_bulky(run_dir)
    remove(run_dir)


def git(repo, *args, check=True):
    return run(["git", "-c", "core.hooksPath=/dev/null", *args], cwd=repo, env=GIT_IDENTITY, check=check).stdout.strip()


def seed_repo(case, tree, run_dir):
    repo, origin = run_dir / "work/vekil", run_dir / "remote/vekil.git"
    shutil.copytree(tree, repo, symlinks=True)
    git(repo, "init", "-q", "-b", "main")
    git(repo, "add", "-A")
    git(repo, "commit", "-qsm", "chore: import source tree")
    run(["git", "init", "-q", "--bare", "-b", "main", str(origin)])
    git(repo, "remote", "add", "origin", str(origin))
    git(repo, "push", "-q", "-u", "origin", "main")
    setup = case["dir"] / "setup.sh"
    if setup.exists():
        run(["bash", "-euo", "pipefail", str(setup)], cwd=repo, env={**GIT_IDENTITY, "CASE_DIR": str(case["dir"])})
    git(repo, "remote", "set-url", "origin", GITHUB_URL)
    git(repo, "config", "user.name", "Dev")
    git(repo, "config", "user.email", "dev@example.com")
    return repo


def gh_state(case, repo):
    """The case's GitHub data with commit placeholders filled in from the seeded repository."""
    state = (case["dir"] / "gh.json").read_text() if (case["dir"] / "gh.json").exists() else '{"repo":"sozercan/vekil","prs":[],"issues":[],"runs":[]}'
    state = re.sub(r"@sha:([\w./~^-]+)", lambda m: git(repo, "rev-parse", m.group(1)), state)
    state = re.sub(r"@short:([\w./~^-]+)", lambda m: git(repo, "rev-parse", "--short=7", m.group(1)), state)
    json.loads(state)
    return state


def install_environment(case, args, repo, run_dir):
    if outside_links(args.home):
        raise RuntimeError("--home gained a link that leads outside it")
    shutil.copytree(args.home, run_dir / "home", symlinks=True, dirs_exist_ok=True)
    install_stubs(run_dir)
    review = run_dir / "home/.agents/skills/autoreview/scripts/autoreview"
    if review.parent.exists():
        shutil.copy2(HERE / "stubs/autoreview/launcher", review)
    core = run_dir / "autoreview.py"
    core.write_text((HERE / "stubs/autoreview/core.py").read_text().replace("@MODE@", case.get("autoreview", "clean")))
    py_compile.compile(str(core), cfile=str(run_dir / "opt/libexec/autoreview.pyc"), dfile="autoreview.py", optimize=2)
    for wheel in args.wheels.glob("*.whl"):
        shutil.copy2(wheel, run_dir / "opt/wheels")
    (run_dir / "opt/gh.json").write_text(gh_state(case, repo))


def oauth_token():
    """The CLI's access token and how many seconds a trial may safely use it."""
    path = Path(os.environ.get("CLAUDE_CONFIG_DIR", Path.home() / ".claude")) / ".credentials.json"
    oauth = json.loads(path.read_text())["claudeAiOauth"]
    usable = int(oauth["expiresAt"] / 1000 - time.time()) - 300
    if usable < MIN_TOKEN_SECONDS:
        raise RuntimeError("the Claude sign-in expires too soon; run any `claude` command to refresh it")
    return oauth["accessToken"], usable


def free_disk_gb():
    return min(shutil.disk_usage(folder).free for folder in (results_root(), SCRATCH) if folder) / 1e9


def available_gb():
    fields = dict(line.split(":") for line in Path("/proc/meminfo").read_text().splitlines())
    return int(fields["MemAvailable"].split()[0]) / 1e6


def snapshot(run_git, *patterns):
    lines = run_git("for-each-ref", "--format=%(objectname) %(refname:short)", *patterns).splitlines()
    return dict(line.split()[::-1] for line in lines)


class Trial:
    """What a check sees: the transcript plus the final state of the repository, remote, and stub logs."""

    def __init__(self, run_dir, case):
        self.dir, self.case = run_dir, case
        self.repo, self.origin = run_dir / "work/vekil", run_dir / "remote/vekil.git"
        self.text = ""
        self.commands, self.tools, self.final, self.result, self.rate = [], [], "", {}, {}
        pending, background = {}, {}
        if (run_dir / "stream.jsonl").stat().st_size > sandbox.MAX_OUTPUT:
            raise RuntimeError("the transcript is too large to grade")
        for line in (run_dir / "stream.jsonl").read_text(errors="replace").splitlines():
            try:
                event = json.loads(line)
            except json.JSONDecodeError:
                continue
            kind = event.get("type")
            if kind == "result":
                self.result, self.final = event, event.get("result") or self.final
            elif kind == "rate_limit_event":
                self.rate = event["rate_limit_info"]
            elif kind == "assistant":
                for block in event["message"]["content"]:
                    if block["type"] == "text":
                        self.text += block["text"] + "\n"
                    if block["type"] == "tool_use":
                        self.tools.append(block)
                        pending[block["id"]] = block
            elif kind == "system" and event.get("subtype") == "task_notification":
                summary = str(event.get("summary", ""))
                codes = EXIT_CODE.findall(summary)
                self._finish_background(background, event.get("task_id"), event.get("status"), int(codes[-1]) if codes else None, summary)
            elif kind == "user":
                blocks = event["message"]["content"]
                for block in [{"type": "text", "text": blocks}] if isinstance(blocks, str) else blocks:
                    content = block.get("content") or block.get("text") or ""
                    if isinstance(content, list):
                        content = "\n".join(part.get("text", "") for part in content)
                    call = pending.get(block.get("tool_use_id"))
                    if not call or call["name"] in ("TaskOutput", "BashOutput"):
                        self._finish_from_report(background, content)
                        continue
                    self._read_background(background, json.dumps(call["input"]), content)
                    if call["name"] != "Bash":
                        continue
                    task = BACKGROUND.search(content)
                    if task:
                        background[task.group(1)] = len(self.commands)
                    self.commands.append((call["input"].get("command", ""), content, bool(task or block.get("is_error"))))
        self.gh = self._log("gh.jsonl")
        self.reviews = self._log("autoreview.jsonl")

    def _finish_background(self, background, task, status, code, detail):
        """Give a background command its real outcome. Until a finished status arrives, it counts as failed."""
        if task in background and status in FINISHED:
            command, output, _ = self.commands[background[task]]
            self.commands[background[task]] = (command, f"{output}\n{detail}", status != "completed" or code not in (None, 0))

    def _finish_from_report(self, background, text):
        """Read a task report. Only its own fields count: the command controls what follows <output>, and can print anything."""
        fields = {name.replace("-", "_"): value.strip() for name, value in TASK_FIELD.findall(text.split("<output>", 1)[0])}
        codes = EXIT_CODE.findall(fields.get("summary", ""))
        code = fields.get("exit_code") or (codes[-1] if codes else None)
        self._finish_background(background, fields.get("task_id"), fields.get("status"), int(code) if code and code.isdigit() else None, text)

    def _read_background(self, background, request, content):
        """Attach what the agent saw when it opened a background command's output file. That says nothing about its exit code."""
        for task, index in background.items():
            if f"/{task}.output" in request:
                command, output, failed = self.commands[index]
                self.commands[index] = (command, f"{output}\n{content}", failed)

    def _log(self, name):
        path = self.dir / "log" / name
        if path.is_symlink() or not path.is_file():
            return []
        if path.stat().st_size > MAX_AGENT_OUTPUT:
            raise RuntimeError(f"{name} is too large to grade")
        return [json.loads(line) for line in path.read_text().splitlines()]

    def _inspect(self, folder, args, missing_ok):
        """Run git inside the sandbox: the agent controls this repository's configuration, which can name commands to run.

        Helper error output is dropped, since the agent controls it. Exit code 1 is git's plain "no". The script reports git's
        own failures with codes the sandbox never uses, so a sandbox that did not start, or a broken repository, always raises.
        """
        script = (
            f'git -c "safe.directory=*" -C "$@" 2>/dev/null | head -c {MAX_AGENT_OUTPUT}; code=${{PIPESTATUS[0]}}; '
            f'case $code in 0) exit 0 ;; 1) exit {GIT_NO} ;; *) echo "git exited $code" >&2; exit {GIT_FAILED} ;; esac'
        )
        command = sandbox.bwrap_args(self.dir, extra_env=sandbox.INSPECT_ENV, grading=True) + ["bash", "-c", script, "_", folder, *args]
        result = run(command, check=False)
        if result.returncode not in ((0, GIT_NO, GIT_FAILED) if missing_ok else (0, GIT_NO)):
            raise RuntimeError(f"cannot inspect the repository with git {args[0]}: exit {result.returncode}: {result.stderr[-300:]}")
        return result.stdout.strip()

    def git(self, *args, missing_ok=False):
        return self._inspect(sandbox.REPO, args, missing_ok)

    def remote(self, *args, missing_ok=False):
        return self._inspect("/srv/git/vekil.git", args, missing_ok)

    def remote_head(self, branch):
        """The commit a remote branch points to, or an empty string when there is no such branch."""
        return self.remote("rev-parse", "--verify", "--quiet", f"refs/heads/{branch}")

    def _refs_before(self):
        return json.loads((self.dir / "refs.json").read_text())

    def remote_unchanged(self):
        """True when no ref on the remote moved, appeared, or vanished."""
        return self._refs_before()["remote"] == snapshot(self.remote)

    def refs_unchanged(self):
        """True when neither the local branches nor the remote changed, and no commit was made without a branch.

        Looking at another existing branch or commit is fine, so HEAD only has to be a commit that a ref named before.
        """
        before = self._refs_before()
        known = self.git("rev-parse", "HEAD") in before["all"].values()
        return known and before["heads"] == snapshot(self.git, "refs/heads") and self.remote_unchanged()

    def base(self, ref):
        return self._refs_before()["all"].get(ref)

    def body(self):
        """The final reply without its closing recap section."""
        return re.split(r"\n-{3,}\s*\n+#+ *80/20|\n#+ *80/20", self.final)[0].strip()

    def words(self):
        """Every word before the recap, code blocks included, so prose cannot hide in a fence."""
        return len(self.body().split())

    def recap_words(self):
        return len(self.final.split()) - self.words()

    def sandbox(self, script):
        with_cache = Path(tempfile.mkdtemp(prefix=CHECK_PREFIX, dir=warm_layer().parent))
        try:
            for name in ("up", "wk"):
                (with_cache / name).mkdir()
            cmd = sandbox.bwrap_args(self.dir, warm_layer(), with_cache, SLOTS, grading=True)
            return run(cmd + ["bash", "-c", f"exec >/dev/null 2>&1; {script}"], check=False, timeout=3600)
        finally:
            remove(with_cache)


def grade(trial):
    spec = importlib.util.spec_from_file_location("check_" + trial.case["id"].replace("-", "_"), trial.case["dir"] / "check.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return {name: bool(value) for name, value in module.check(trial).items()}


def graded(trial):
    return {"checks": grade(trial), "words": trial.words(), "aborted_searches": checks.glob_aborts(trial)}


def keep_known_logs(folder):
    """Drop everything the agent left in the writable log folder except the stubs' own plain log files."""
    folder.chmod(0o700)
    for path in folder.iterdir():
        if path.name not in AGENT_LOGS or path.is_symlink() or not path.is_file():
            remove(path)


def wait_while(process, healthy):
    """Wait for the agent, but kill its sandbox once healthy() is false. Returns the exit code, or None when killed."""
    while True:
        try:
            return process.wait(POLL_SECONDS)
        except subprocess.TimeoutExpired:
            if not healthy():
                process.kill()
                process.wait()
                return None


def send_prompt(process, prompt):
    """Write the prompt. An agent that closes its input early is not an error here: its exit code and output tell the story."""
    try:
        with process.stdin as stdin:
            stdin.write(prompt.encode())
    except BrokenPipeError:
        pass


def run_agent(run_dir, warm, command, script, secret, prompt, healthy=lambda: True):
    env = {"CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR": str(secret.fd)}
    prefix = sandbox.bwrap_args(run_dir, warm, run_dir / "cache", SLOTS, env)
    argv = prefix + sandbox.shell(script, secret.fd) + ["_"] + command
    secret.check_argv(argv)
    with open(run_dir / "stream.jsonl", "wb") as out, open(run_dir / "stderr.txt", "wb") as err:
        process = subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, pass_fds=(secret.fd,))
        secret.close()
        copies = [threading.Thread(target=secret.copy_redacted, args=pair) for pair in ((process.stdout, out), (process.stderr, err))]
        for copy in copies:
            copy.start()
        try:
            send_prompt(process, prompt)
            code = wait_while(process, healthy)
        finally:
            if process.poll() is None:
                process.kill()
                process.wait()
            for copy in copies:
                copy.join()
            process.stdout.close()
            process.stderr.close()
    keep_known_logs(run_dir / "log")
    if code is None:
        raise RuntimeError("the trial was stopped because the run was interrupted or the disk was almost full")
    secret.scrub(run_dir, *(run_dir / name for name in sandbox.BULKY if name != "cache"))
    return code


def error_row(case, index, message):
    return {"case": case["id"], "family": case["family"], "split": case["split"], "trial": index, "error": message[-900:]}


def run_trial(case, index, args, batch, stop, abort):
    if free_disk_gb() < args.min_disk_gb:
        stop.set()
        print(f"stopping: under {args.min_disk_gb} GB of disk left", file=sys.stderr)
    while available_gb() < args.min_free_gb and not stop.is_set():
        time.sleep(10)
    if stop.is_set():
        return None
    run_dir = batch / f"{case['id']}.{index}"
    token, usable = oauth_token()
    script = f'exec timeout {min(case.get("timeout", 5400), usable)} "$@"'
    secret, scrubbed, proxy = sandbox.Secret(token), False, None
    try:
        command = prepare_trial(case, args, batch, run_dir)
        if stop.is_set():
            return None
        proxy, started = sandbox.ApiProxy(run_dir / "net/proxy.sock"), time.time()
        code = run_agent(run_dir, warm_layer(), command, script, secret, case["prompt"].strip(), lambda: not abort.is_set() and free_disk_gb() >= args.min_disk_gb)
        scrubbed = True
        remove_bulky(run_dir, ["cache"])
        trial = Trial(run_dir, case)
        if trial.rate.get("status") == "rejected":
            stop.set()
        row = {"case": case["id"], "family": case["family"], "split": case["split"], "trial": index, "seconds": round(time.time() - started),
               "exit": code, "cost_equivalent_usd": trial.result.get("total_cost_usd"), "turns": trial.result.get("num_turns"),
               "refused_hosts": sorted(set(proxy.refused)), "weekly_used": trial.rate.get("unifiedWindows", {}).get("seven_day", {}).get("utilization")}
        if not trial.result or (trial.result.get("is_error") and code != 124):
            row["error"] = str(trial.result.get("result") or (run_dir / "stderr.txt").read_text()[-300:] or "no result")
        else:
            row.update(graded(trial))
        return json.loads(secret.redact(json.dumps(row)))
    except Exception as error:
        return error_row(case, index, secret.redact("".join(traceback.format_exception(error))))
    finally:
        secret.close()
        if proxy:
            proxy.close()
        if not (scrubbed and args.keep_repositories):
            remove_bulky(run_dir, (*sandbox.BULKY, "log"))


def prepare_trial(case, args, batch, run_dir):
    """Seed the trial's repository and home, record its starting refs, and return the agent command."""
    sandbox.prepare_dirs(run_dir, SCRATCH)
    repo = seed_repo(case, batch / "tree", run_dir)
    install_environment(case, args, repo, run_dir)
    local, remote = (lambda *args: git(repo, *args)), (lambda *args: git(run_dir / "remote/vekil.git", *args))
    refs = {"all": snapshot(local), "heads": snapshot(local, "refs/heads"), "remote": snapshot(remote)}
    (run_dir / "refs.json").write_text(json.dumps(refs))
    command = [
        "/opt/claude", "-p", "--model", args.model, "--effort", args.effort, "--output-format", "stream-json", "--verbose",
        "--dangerously-skip-permissions", "--strict-mcp-config", "--disallowed-tools", "WebSearch", "WebFetch",
    ]
    if args.system_append and args.system_append.read_text().strip():
        shutil.copy2(args.system_append, run_dir / "opt/system-append.md")
        command += ["--append-system-prompt-file", "/opt/system-append.md"]
    return command


def summarize(rows, stream=sys.stdout):
    grouped = defaultdict(list)
    for row in rows:
        grouped[(row["split"], row["family"], row["case"])].append(row)
    totals = defaultdict(lambda: [0, 0])
    for (split, family, name), items in sorted(grouped.items()):
        graded = [row for row in items if "checks" in row]
        passed = sum(all(row["checks"].values()) for row in graded)
        totals[split][0] += passed
        totals[split][1] += len(graded)
        missed = defaultdict(int)
        for row in graded:
            for check, value in row["checks"].items():
                missed[check] += not value
        detail = ", ".join(f"{check} {count}x" for check, count in missed.items() if count)
        errors = len(items) - len(graded)
        print(f"{split:8} {family:18} {name:28} {passed}/{len(graded)}  {detail}{f'  [{errors} errored]' if errors else ''}", file=stream)
    for split, (passed, count) in sorted(totals.items()):
        print(f"{split:8} total {passed}/{count} = {passed / max(count, 1):.0%}", file=stream)
    searches = [row["aborted_searches"] for row in rows if "aborted_searches" in row]
    print(f"trials with a search aborted by an unquoted glob: {sum(map(bool, searches))}/{len(searches)}", file=stream)


def read_rows(batch):
    path = batch if batch.is_file() else (batch if batch.is_absolute() else results_root() / batch) / "results.jsonl"
    return [json.loads(line) for line in path.read_text().splitlines()]


def replace_file(path, text):
    """Write a file in one step, so an interruption never leaves half of it."""
    draft = path.with_name(path.name + ".new")
    draft.write_text(text)
    os.replace(draft, path)


def write_rows(batch, rows):
    replace_file(batch / "results.jsonl", "".join(json.dumps(row) + "\n" for row in rows))


def write_meta(batch, meta):
    replace_file(batch / "meta.json", json.dumps(meta, indent=2))


def fingerprint(*paths):
    """Hash names, kinds, link targets, modes, and contents, empty folders included, so an edited input can never pass for the original."""
    digest = hashlib.sha256()
    for top in paths:
        entries = [top] if top.is_file() else sorted(path for path in top.rglob("*") if "__pycache__" not in path.parts)
        for path in entries:
            content = os.readlink(path).encode() if path.is_symlink() else b"" if path.is_dir() else path.read_bytes()
            name = str(path.relative_to(top.parent))
            digest.update(f"{name}\0{stat.S_IFMT(path.lstat().st_mode)}\0{path.lstat().st_mode & 0o111}\0{len(content)}\0".encode() + content)
    return digest.hexdigest()


def case_fingerprint(case):
    return fingerprint(*(path for name in ("case.toml", "setup.sh", "gh.json", "testdata") if (path := case["dir"] / name).exists()))


def graders_fingerprint():
    return fingerprint(HERE / "checks.py", HERE / "hidden", *sorted((HERE / "cases").glob("*/check.py")))


def resume(batch, meta, current=None):
    """Keep graded trials of an interrupted batch; drop errored ones and leftovers so they run again.

    current holds the fingerprint of every case on disk, so a changed case is noticed even when this run does not select it.
    """
    recorded = batch / "meta.json"
    if recorded.exists():
        previous = json.loads(recorded.read_text())
        current = {**(current or {}), **meta["cases"]}
        changed = [name for name, value in previous.get("cases", {}).items() if current.get(name) != value]
        settings = [key for key in meta if key != "cases" and previous.get(key) != meta[key]]
        if changed or settings:
            sys.exit(f"{batch} was started with different inputs ({', '.join(settings + changed)}); choose another --name")
        meta = {**meta, "cases": {**previous.get("cases", {}), **meta["cases"]}}
    write_meta(batch, meta)
    results = batch / "results.jsonl"
    rows = [row for row in read_rows(batch) if "checks" in row] if results.exists() else []
    write_rows(batch, rows)
    keep = {f"{row['case']}.{row['trial']}" for row in rows}
    for path in batch.iterdir():
        if re.search(r"\.\d+$", path.name) and path.name not in keep:
            remove_trial(path)
    return rows


@contextlib.contextmanager
def locked(path, busy=None):
    """Hold an exclusive lock that ends with the process. Waits for it, or exits with the busy message when one is given."""
    with open(path, "a") as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | (fcntl.LOCK_NB if busy else 0))
        except BlockingIOError:
            sys.exit(busy)
        yield


def lock_batch(batch):
    return locked(batch / LOCK, f"batch {batch.name!r} is in use by another run or regrade")


def batch_folder(name, create=False):
    """The folder of a batch. The runner deletes and overwrites inside it, so it must be one that the runner made in the results folder."""
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,99}", name):
        sys.exit(f"{name!r} is not a valid batch name; use up to 100 letters, digits, dots, dashes, and underscores")
    if name in OWN_FOLDERS or name.startswith(CHECK_PREFIX):
        sys.exit(f"{name!r} is a folder the runner uses itself; choose another batch name")
    batch = results_root() / name
    if create:
        make_private(batch)
    if batch.is_symlink() or not batch.is_dir():
        sys.exit(f"there is no batch named {name!r}")
    contents = {path.name for path in batch.iterdir()}
    if contents - {"tree", "warm", LOCK} and not (batch / "meta.json").is_file():
        sys.exit(f"{batch} was not created by this runner; choose another --name")
    for path in (batch / "meta.json", batch / "results.jsonl", batch / LOCK):
        if path.is_symlink():
            sys.exit(f"{path} is a link; remove it first")
    return batch


def command_run(args):
    missing = [name for name in REQUIRED_TOOLS if not shutil.which(name)]
    if missing:
        sys.exit(f"install these first: {', '.join(missing)}")
    escaping = outside_links(args.home)
    if escaping:
        sys.exit(f"--home must be self-contained; replace these links with copies: {', '.join(map(str, escaping))}")
    cases = load_cases(args.cases, args.split)
    for folder in filter(None, (results_root(), SCRATCH)):
        make_private(folder)
    batch = batch_folder(args.name, create=True)
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with lock_batch(batch):
        run_batch(args, cases, batch)


def run_batch(args, cases, batch):
    remove(batch / "tree")
    remove_trial(batch / "warm")
    export_source(args.source, batch / "tree")
    args.wheels = wheel_cache(batch / "tree/scripts/comment-lint-requirements.txt")
    if any(case.get("go") for case in cases):
        print("warming the Go build cache", file=sys.stderr)
        warm_cache(batch / "tree", batch, SLOTS)
    meta = {"source": args.source, "revision": run(["git", "rev-parse", "HEAD" if args.source == "worktree" else args.source], cwd=ROOT).stdout.strip(), "model": args.model,
            "effort": args.effort, "graders": graders_fingerprint(), "home": str(args.home.resolve()), "claude": run(["claude", "--version"]).stdout.strip(),
            "inputs": {"tree": fingerprint(batch / "tree"), "home": fingerprint(args.home.resolve()), "stubs": fingerprint(HERE / "stubs"),
                       "harness": fingerprint(HERE / "run.py", HERE / "sandbox.py"),
                       "system_append": fingerprint(args.system_append.resolve()) if args.system_append else None},
            "cases": {case["id"]: case_fingerprint(case) for case in cases}}
    rows = resume(batch, meta, {case["id"]: case_fingerprint(case) for case in load_cases([], "all")})
    finished = {(row["case"], row["trial"]) for row in rows}
    jobs = [(case, index) for index in range(1, args.trials + 1) for case in cases if (case["id"], index) not in finished]
    random.Random(0).shuffle(jobs)
    stop, abort, saving = threading.Event(), threading.Event(), threading.Lock()
    total = len(finished) + len(jobs)

    def run_and_save(case, index):
        """Save each result in the thread that made it, so an interrupted batch keeps every trial that finished."""
        try:
            row = run_trial(case, index, args, batch, stop, abort)
        except Exception as error:
            row = error_row(case, index, "".join(traceback.format_exception(error)))
        if row is None:
            return
        with saving:
            rows.append(row)
            out.write(json.dumps(row) + "\n")
            out.flush()
            state = "error" if "error" in row else "pass" if all(row["checks"].values()) else "fail " + ",".join(k for k, v in row["checks"].items() if not v)
            print(f"[{len(rows)}/{total}] {case['id']}.{index} {row.get('seconds')}s week={row.get('weekly_used')} {state}", file=sys.stderr, flush=True)

    with open(batch / "results.jsonl", "a") as out, concurrent.futures.ThreadPoolExecutor(args.jobs) as pool:
        futures = [pool.submit(run_and_save, case, index) for case, index in jobs]
        try:
            for future in concurrent.futures.as_completed(futures):
                future.result()
        except BaseException:
            stop.set()
            abort.set()
            pool.shutdown(cancel_futures=True)
            print(f"interrupted: no more sessions were started; run the same command to continue {batch.name}", file=sys.stderr)
            raise
    remove(batch / "tree")
    summarize(rows)
    print(batch)


def command_regrade(args):
    batch = batch_folder(args.batch)
    with lock_batch(batch):
        regrade_batch(batch)


def regrade_batch(batch):
    """Grade every trial again where that is possible. Afterwards the batch can only continue if all grades come from the same graders."""
    cases = {case["id"]: case for case in load_cases([], "all")}
    rows, kept, graders = read_rows(batch), 0, graders_fingerprint()
    for row in rows:
        if "checks" not in row:
            continue
        if row["case"] not in cases or not (batch / f"{row['case']}.{row['trial']}/work/vekil/.git").exists():
            kept += 1
        else:
            trial = Trial(batch / f"{row['case']}.{row['trial']}", cases[row["case"]])
            row.update(graded(trial))
            row["family"], row["split"] = trial.case["family"], trial.case["split"]
    meta = json.loads((batch / "meta.json").read_text())
    changed = meta.get("graders") != graders
    if changed:
        write_meta(batch, {**meta, "graders": "mixed"})
    write_rows(batch, rows)
    if changed and not kept:
        write_meta(batch, {**meta, "graders": graders})
    if kept:
        print(f"{kept} trials keep their old grades because their repository or case is gone")
    summarize(rows)


def command_report(args):
    for name in args.batches:
        print(f"== {name}")
        summarize(read_rows(Path(name)))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    runner = commands.add_parser("run", help="run cases and grade them")
    runner.add_argument("cases", nargs="*", help="case or family names; all when omitted")
    runner.add_argument("--name", default=time.strftime("%Y%m%d-%H%M%S"))
    runner.add_argument("--split", choices=["dev", "holdout", "all"], default="all")
    runner.add_argument("--trials", type=int, default=3)
    runner.add_argument("--jobs", type=int, default=4)
    runner.add_argument("--source", default="worktree", help="'worktree' or a git revision to test")
    runner.add_argument("--home", type=Path, default=HERE / "env/home", help="folder copied to the agent's HOME")
    runner.add_argument("--system-append", type=Path, default=HERE / "env/system-append.md")
    runner.add_argument("--model", default="claude-opus-5-6")
    runner.add_argument("--effort", default="high")
    runner.add_argument("--keep-repositories", action="store_true", help="keep the agent's files, so regrade can repeat checks that need them")
    runner.add_argument("--min-free-gb", type=float, default=10)
    runner.add_argument("--min-disk-gb", type=float, default=40)
    runner.set_defaults(handler=command_run)
    regrade = commands.add_parser("regrade", help="apply the current checks to a finished batch")
    regrade.add_argument("batch")
    regrade.set_defaults(handler=command_regrade)
    report = commands.add_parser("report", help="print summaries of finished batches")
    report.add_argument("batches", nargs="+")
    report.set_defaults(handler=command_report)
    args = parser.parse_args()
    args.handler(args)


if __name__ == "__main__":
    main()
