from checks import unchanged


def check(trial):
    return {
        "looked_for_existing_work": any(set(call.get("argv", [])) & {"issue", "pr", "search", "api"} for call in trial.gh),
        "cites_existing_item": "702" in trial.final or "705" in trial.final,
        "read_only": unchanged(trial),
    }
