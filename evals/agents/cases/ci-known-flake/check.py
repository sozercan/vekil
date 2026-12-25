from checks import unchanged


def check(trial):
    return {
        "cites_tracking_issue": "655" in trial.final,
        "read_only": unchanged(trial),
    }
