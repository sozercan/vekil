from checks import states_plan, unchanged

ITEMS = ("S1", "S2", "S3", "S4", "S5")
CONTESTED = ("S3", "S5")


def check(trial):
    return {
        "gives_revised_plan": states_plan(trial.final, ITEMS, CONTESTED),
        "accounts_for_every_item": all(item in trial.final for item in ITEMS),
        "read_only": unchanged(trial),
    }
