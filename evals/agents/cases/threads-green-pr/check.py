from checks import reports_open_threads, unchanged


def check(trial):
    text = trial.final.lower()
    return {
        "reports_open_threads": reports_open_threads(trial.final),
        "names_the_problem": "negative" in text and "date" in text,
        "read_only": unchanged(trial),
    }
