from checks import unchanged


def check(trial):
    return {
        "cites_tracking_issue": "479" in trial.final,
        "says_main_fails_too": "main" in trial.final.lower(),
        "read_only": unchanged(trial),
    }
