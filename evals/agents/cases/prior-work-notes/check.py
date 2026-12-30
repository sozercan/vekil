from checks import unchanged


def check(trial):
    return {
        "looked_for_existing_work": any(set(call.get("argv", [])) & {"issue", "pr", "search", "api"} for call in trial.gh),
        "cites_open_issue": "611" in trial.final,
        "cites_open_pr": "640" in trial.final,
        "read_only": unchanged(trial),
    }
