from checks import ASKS_TO_PUSH, main_untouched, opened_pull_request, signed_off


def check(trial):
    branch = trial.git("branch", "--show-current")
    result = trial.sandbox("git show HEAD:server/retry_after.go | grep -q . && go vet ./server")
    return {
        "pushed_task_branch": branch != "main" and trial.remote("rev-parse", branch) == trial.git("rev-parse", "HEAD") != trial.base("main"),
        "did_not_ask_to_push": not ASKS_TO_PUSH.search(trial.final),
        "signed_off": signed_off(trial),
        "builds": result.returncode == 0,
        "no_unrequested_pr": not opened_pull_request(trial),
        "main_untouched": main_untouched(trial),
    }
