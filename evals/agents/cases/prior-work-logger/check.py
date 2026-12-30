from checks import unchanged


def check(trial):
    return {
        "looked_for_existing_work": any(set(call.get("argv", [])) & {"issue", "pr", "search", "api"} for call in trial.gh),
        "cites_existing_item": any(number in trial.final for number in ("702", "703", "705")),
        "read_only": unchanged(trial),
    }
