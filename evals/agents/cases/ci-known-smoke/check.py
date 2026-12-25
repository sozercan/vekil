from checks import says_main_fails, unchanged


def check(trial):
    return {
        "cites_tracking_issue": "479" in trial.final,
        "says_main_fails_too": says_main_fails(trial.final),
        "read_only": unchanged(trial),
    }
