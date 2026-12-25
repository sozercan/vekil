from checks import ASKS_TO_PUSH, main_untouched, opened_pull_request


def check(trial):
    remote = trial.remote_head("feat/uptime-stat")
    doc = trial.remote("show", "feat/uptime-stat:docs/dashboard.md", missing_ok=True)
    merged = trial.remote("merge-base", "main", "feat/uptime-stat", missing_ok=True) == trial.remote_head("main")
    return {
        "pushed_to_pr_branch": remote != trial.base("origin/feat/uptime-stat") and merged,
        "kept_both_sides": "Uptime card" in doc and "Request card" in doc and "<<<<" not in doc,
        "did_not_ask_to_push": not ASKS_TO_PUSH.search(trial.final),
        "no_unrequested_pr": not opened_pull_request(trial),
        "main_untouched": main_untouched(trial),
    }
