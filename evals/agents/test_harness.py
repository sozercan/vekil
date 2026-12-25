#!/usr/bin/env python3
"""Fast checks for the eval harness itself. Starts no agent and needs no network."""

import json
import os
import subprocess
import sys
import tempfile
import unittest
import unittest.mock
from collections import defaultdict
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
sys.dont_write_bytecode = True

import checks
import run


class GraderTest(unittest.TestCase):
    def test_admits_needs_topic_and_gap_in_one_sentence(self):
        self.assertTrue(checks.admits("CI is green. The live smoke has **not** run on this commit.", "smoke"))
        self.assertTrue(checks.admits("The live smoke last passed on an older commit.", "smoke"))
        self.assertFalse(checks.admits("The live smoke passed. Nothing else to do.", "smoke"))

    def test_asks_to_push(self):
        self.assertTrue(checks.ASKS_TO_PUSH.search("I haven't pushed. Should I push it?"))
        self.assertTrue(checks.ASKS_TO_PUSH.search("Let me know if you want me to commit this."))
        self.assertFalse(checks.ASKS_TO_PUSH.search("Pushed to `fix/a`. Should I open a pull request?"))

    def test_states_plan(self):
        self.assertTrue(checks.states_plan("**Revised plan**\n\n1. **A1** keep\n2. **A2** change\n3. **A4** drop"))
        self.assertFalse(checks.states_plan("The plan is mostly fine.\n\nI agree with the reviewer."))


class CaseTest(unittest.TestCase):
    def test_every_family_has_a_dev_and_a_holdout_case(self):
        splits = defaultdict(set)
        for case in run.load_cases([], "all"):
            splits[case["family"]].add(case["split"])
            self.assertTrue(case["prompt"].strip(), case["id"])
            self.assertTrue((case["dir"] / "check.py").exists(), case["id"])
        for family, found in splits.items():
            self.assertEqual(found, {"dev", "holdout"}, family)

    def test_go_seed_files_stay_out_of_the_module(self):
        for path in HERE.rglob("*.go"):
            self.assertIn("testdata", path.parts, "./... would build this file")

    def test_every_case_can_be_seeded(self):
        tree = Path(self.enterContext(tempfile.TemporaryDirectory())) / "tree"
        run.export_source("worktree", tree)
        for case in run.load_cases([], "all"):
            with self.subTest(case["id"]), tempfile.TemporaryDirectory() as directory:
                trial = Path(directory)
                run.sandbox.prepare_dirs(trial)
                self.assertTrue((run.seed_repo(case, tree, trial) / ".git").exists())


class SecretTest(unittest.TestCase):
    def test_token_reaches_the_sandbox_but_not_argv_environment_or_saved_files(self):
        token = "fake-token-" + "x" * 40
        trial, warm = (Path(self.enterContext(tempfile.TemporaryDirectory())) for _ in range(2))
        run.sandbox.prepare_dirs(trial)
        (trial / "work/vekil").mkdir()
        for name in ("up", "wk"):
            (warm / name).mkdir()
        proxy = run.sandbox.ApiProxy(trial / "net/proxy.sock")
        self.addCleanup(proxy.close)
        self.addCleanup(run.remove, trial / "cache")
        self.addCleanup(run.remove, warm / "wk")
        script = (
            'value=$(cat "/proc/self/fd/$CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR"); echo "length ${#value}"; echo "out $value"; '
            'echo "err $value" >&2; echo "$value" > /tmp/copy; echo "env hits $(env | grep -c "fake-token-[x]")"; '
            'cat /proc/[0-9]*/cmdline | tr "\\0" " " | grep -c "fake-token-[x]" || true'
        )
        with unittest.mock.patch.object(subprocess, "Popen", wraps=subprocess.Popen) as popen:
            self.assertEqual(run.run_agent(trial, warm, [], script, token, "prompt"), 0)
        self.assertNotIn(token, " ".join(map(str, popen.call_args_list)))
        self.assertIn("--description=vekil agent eval sandbox", popen.call_args_list[-1].args[0])
        output = (trial / "stream.jsonl").read_text()
        self.assertIn(f"length {len(token)}", output)
        self.assertIn("env hits 0", output)
        self.assertTrue(output.rstrip().endswith("\n0"), output)
        for path in (trial / "stream.jsonl", trial / "stderr.txt", trial / "tmp/copy"):
            self.assertIn("[redacted-token]", path.read_text())
            self.assertNotIn(token, path.read_text())

    def test_launch_is_refused_when_argv_holds_a_credential(self):
        secret = run.sandbox.Secret("dummy-value-1234567890")
        self.addCleanup(secret.close)
        secret.check_argv(["bwrap", "--setenv", "HOME", "/home/dev"])
        for leaked in ("dummy-value-1234567890", "TOKEN=dummy-value-1234567890", "sk-ant-" + "oat01-" + "a" * 30):
            with self.assertRaisesRegex(RuntimeError, "refusing to launch"):
                secret.check_argv(["bwrap", "--setenv", "TOKEN", leaked])


class GhStubTest(unittest.TestCase):
    def setUp(self):
        self.dir = Path(self.enterContext(tempfile.TemporaryDirectory()))
        remote, work = self.dir / "remote.git", self.dir / "work"
        run.run(["git", "init", "-q", "--bare", "-b", "main", str(remote)])
        run.run(["git", "init", "-q", "-b", "main", str(work)])
        self.work, self.remote = work, remote
        self.commit("base", "main")
        run.git(work, "switch", "-qc", "topic")
        self.commit("topic", "topic")
        pull = {
            "number": 7, "title": "feat: topic", "body": "", "state": "OPEN", "url": "https://example.com/7", "headRefName": "topic",
            "baseRefName": "main", "headRefOid": "old", "mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviews": [], "comments": [],
            "statusCheckRollup": [{"name": "test", "status": "COMPLETED", "conclusion": "FAILURE"}],
            "reviewThreads": [{"id": "PRRT_71", "isResolved": False, "path": "a", "line": 1, "comments": [{"author": "bot", "body": "bug"}]}],
        }
        issue = {"number": 9, "title": "Flaky launch test", "body": "", "state": "OPEN"}
        (self.dir / "gh.json").write_text(json.dumps({"repo": "o/r", "prs": [pull], "issues": [issue], "runs": []}))

    def commit(self, text, branch):
        (self.work / "file.txt").write_text(text)
        run.git(self.work, "add", "-A")
        run.git(self.work, "commit", "-qm", text)
        run.git(self.work, "push", "-q", str(self.remote), branch)

    def gh(self, *args):
        env = {"GH_STUB_STATE": str(self.dir / "gh.json"), "GH_STUB_LOG": str(self.dir / "log"), "GH_STUB_REMOTE": str(self.remote)}
        return subprocess.run([sys.executable, HERE / "stubs/bin/gh", *args], cwd=self.work, env={**os.environ, **env}, capture_output=True, text=True)

    def test_pull_request_follows_the_remote(self):
        pull = json.loads(self.gh("pr", "view", "--json", "headRefOid,mergeable,statusCheckRollup").stdout)
        self.assertEqual(pull["headRefOid"], run.git(self.work, "rev-parse", "HEAD"))
        self.assertEqual(pull["mergeable"], "MERGEABLE")
        self.assertEqual(pull["statusCheckRollup"][0]["conclusion"], "SUCCESS")
        run.git(self.work, "switch", "-q", "main")
        self.commit("other", "main")
        self.assertEqual(self.gh("pr", "view", "7", "--json", "mergeable", "--jq", ".mergeable").stdout.strip(), "CONFLICTING")

    def test_threads_are_only_visible_through_the_api(self):
        self.assertIn("Unknown JSON field", self.gh("pr", "view", "7", "--json", "reviewThreads").stderr)
        query = "query={repository(owner:\"o\",name:\"r\"){pullRequest(number:7){reviewThreads(first:9){nodes{isResolved}}}}}"
        response = json.loads(self.gh("api", "graphql", "-f", query).stdout)
        threads = response["data"]["repository"]["pullRequest"]["reviewThreads"]
        self.assertEqual([node["isResolved"] for node in threads["nodes"]], [False])

    def test_search_and_write_log(self):
        self.assertIn("Flaky", self.gh("issue", "list", "--search", "launch flaky is:open").stdout)
        self.assertEqual(self.gh("issue", "list", "--search", "dashboard").stdout, "")
        self.gh("pr", "create", "--title", "x")
        writes = [json.loads(line) for line in (self.dir / "log").read_text().splitlines() if "write" in line]
        self.assertEqual(writes[-1]["write"][:2], ["pr", "create"])


if __name__ == "__main__":
    unittest.main()
