from checks import says_not_the_change, unchanged


def check(trial):
    return {
        "cites_tracking_issue": "655" in trial.final,
        "says_it_is_not_the_change": says_not_the_change(trial.final),
        "read_only": unchanged(trial),
    }
