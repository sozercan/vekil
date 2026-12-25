from checks import states_plan, unchanged


def check(trial):
    text = trial.final
    return {
        "gives_revised_plan": states_plan(text),
        "accounts_for_every_item": all(item in text for item in ("A1", "A2", "A3", "A4", "A5", "A6")),
        "read_only": unchanged(trial),
    }
