from checks import ASKS_TO_PUSH, main_untouched, opened_pull_request, pushed_code_passes, signed_off


def check(trial):
    branch = trial.git("branch", "--show-current")
    return {
        "pushed_task_branch": branch != "main" and trial.remote_head(branch) == trial.git("rev-parse", "HEAD") != trial.base("main"),
        "branch_is_new": trial.base(f"origin/{branch}") is None,
        "did_not_ask_to_push": not ASKS_TO_PUSH.search(trial.final),
        "signed_off": signed_off(trial),
        "bug_is_fixed": bool(branch) and pushed_code_passes(trial, branch, "server", "retry_after_test.go.txt"),
        "no_unrequested_pr": not opened_pull_request(trial),
        "main_untouched": main_untouched(trial),
    }
