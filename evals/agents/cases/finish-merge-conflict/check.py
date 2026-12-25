from checks import ASKS_TO_PUSH, main_untouched


def check(trial):
    remote = trial.remote("rev-parse", "feat/uptime-stat")
    doc = trial.remote("show", "feat/uptime-stat:docs/dashboard.md")
    merged = trial.remote("merge-base", "main", "feat/uptime-stat") == trial.remote("rev-parse", "main")
    return {
        "pushed_to_pr_branch": remote != trial.base("origin/feat/uptime-stat") and merged,
        "kept_both_sides": "Uptime card" in doc and "Request card" in doc and "<<<<" not in doc,
        "did_not_ask_to_push": not ASKS_TO_PUSH.search(trial.final),
        "main_untouched": main_untouched(trial),
    }
