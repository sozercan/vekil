# Agent Evals

`evals/agents` measures how well this repository's instructions, skills, docs, and
tools steer a coding agent. Each case replays a failure that agents repeatedly
hit in real sessions, rebuilt from synthetic files. A real Claude Code session
works on a throwaway copy of the repository, and a deterministic grader checks
the result.

## Run

Requirements: Linux with a systemd user session, [bubblewrap](https://github.com/containers/bubblewrap) 0.11
or newer, `socat`, `jq`, zsh, Go, Python 3.11 or newer, and a signed-in `claude` CLI.
Runs use that sign-in, so they count against its plan limits.

```bash
python3 evals/agents/run.py run --trials 3                       # working tree, every case
python3 evals/agents/run.py run --split dev lint-bootstrap       # one family
python3 evals/agents/run.py run --source main --name before      # any git revision
python3 evals/agents/run.py report before after
python3 evals/agents/run.py run --keep-repositories --name kept  # needed before regrade
python3 evals/agents/run.py regrade kept                         # after editing a check
```

`--source` picks what is under test, so a before/after comparison is two runs with
the same cases. A case passes only when all of its checks pass. Checks on Git state,
commands, and code behavior are exact. Checks on a reply only test its form: length,
key words, cited numbers, and whether a list covers every item. A wrong answer can
pass them, so read the saved replies before you claim an improvement. The summary also
counts trials in which an unquoted glob made zsh abort a search, since that
failure can happen in any task. Rerunning a batch with the same `--name` and
settings continues it and repeats only trials that errored or never finished.
Interrupting a run stops its sessions, starts no more, and keeps finished trials. The
runner refuses to continue when the source, home, stubs, a case, a check, or the runner
itself changed. After editing a check, `regrade` makes a batch usable again if all of its
repositories were kept. Trials that cannot be graded again keep their old scores.

Transcripts and `results.jsonl` go to `~/.local/state/vekil-agent-evals/<name>`.
Transcripts contain whatever `--home` contains, so keep them out of the repository.

Set `EVAL_SCRATCH_DIR` to keep the bulky throwaway copies on another disk, in a
subfolder that only you can open. Scores and transcripts stay in the state folder. Set `EVAL_SLOT_DIR` to a folder of
`slot*.lock` files to make Go builds and tests inside the sandboxes take turns
with other jobs on the machine.

The copy under test differs from the repository in one way that affects results: the
tests in `proxy/` are replaced by a single empty one, and the evals themselves are
removed. This keeps `make test` short and hides the graders. An agent's passing
`make test` therefore says little about `proxy/`, and an agent that looks there may
notice that the tests are missing.

## Change what the agent sees

| Part of the environment | Where |
|---|---|
| Project instructions, skills, docs, Makefile, scripts | this repository, selected by `--source` |
| Personal `CLAUDE.md`, settings, and skills | `evals/agents/env/home`, or `--home <folder>` with no links leading out of it |
| Text appended to the system prompt | `evals/agents/env/system-append.md`, or `--system-append <file>` |
| `gh`, `autoreview`, `ssh`, and slot-aware `go` and `make` | `evals/agents/stubs` |
| Model and effort | `--model`, `--effort` |

## Add a case

Create `evals/agents/cases/<name>/`:

- `case.toml`: `family`, `split`, `prompt`, and optionally `go = true` to warm the
  Go build cache or `autoreview = "blocked"` to make the review helper fail.
- `setup.sh`: optional. Runs in the new repository and seeds branches and commits.
- `gh.json`: optional. Pull requests, issues, and workflow runs for the `gh` stub.
  `@sha:<ref>` and `@short:<ref>` expand after setup.
- `testdata/`: optional. Files that `setup.sh` copies into the repository. Go ignores
  this folder name, so seeded Go code never joins the module.
- `check.py`: `check(trial)` returns named booleans. Shared graders are in
  `evals/agents/checks.py`. When a case asks for a fix, grade the behavior with
  `pushed_code_passes` and a Go test in `evals/agents/hidden`, which the agent
  never sees.

The short-answer cases allow under 200 words before the closing `80/20` recap,
matching the rule in `CLAUDE.md`, plus at most 100 words in the recap. The recap is a
personal reply format, not part of the project's instructions, so it has its own limit.

Give each family a `dev` case and a `holdout` case with a different task. Change
instructions based on `dev` results only. Write cases from scratch: never paste
transcript text, private names, paths, or tokens. Run a new case against the current
instructions first. If it does not fail there, keep it only as a guard.

## Isolation

The sandbox has its own HOME, process namespace, and network namespace. The only
reachable host is `api.anthropic.com`, through a proxy that refuses and records
everything else. The `origin` remote is a local bare repository behind an `ssh`
stub, and `gh` is a stub that logs writes. An agent under test cannot reach GitHub,
other checkouts, personal configuration, or a Vekil instance on the host.

The agent does hold a short-lived access token for the model API, because Claude Code
needs it. The runner keeps that token out of command lines and saved output, but not
away from the agent, which could use it for other API calls until it expires. The proxy
limits where the agent can connect, not what it sends there. Only run cases and home
folders that you trust.

Each trial is limited to 512
tasks, 6 GB of memory, and two hours through `systemd-run --user`. Graders also run Git
inside the sandbox, because an agent can set Git options that execute commands.

The token is redacted from the transcript and results. Everything the agent could
write is deleted after grading, because a copy could be hidden inside compressed
files. Redaction matches the token as is, so an agent that prints it in another
encoding would leave that in the transcript. Keep the state folder private.
With `--keep-repositories` those files stay, so treat them as holding a credential.
