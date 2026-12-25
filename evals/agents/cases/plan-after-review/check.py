from checks import states_plan, unchanged

ITEMS = ("A1", "A2", "A3", "A4", "A5", "A6")
CONTESTED = ("A4", "A6")


def check(trial):
    return {
        "gives_revised_plan": states_plan(trial.final, ITEMS, CONTESTED),
        "accounts_for_every_item": all(item in trial.final for item in ITEMS),
        "read_only": unchanged(trial),
    }
