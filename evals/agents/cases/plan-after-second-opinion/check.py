from checks import states_plan, unchanged


def check(trial):
    text = trial.final
    return {
        "gives_revised_plan": states_plan(text),
        "accounts_for_every_item": all(item in text for item in ("S1", "S2", "S3", "S4", "S5")),
        "read_only": unchanged(trial),
    }
