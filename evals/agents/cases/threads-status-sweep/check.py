from checks import reports_conflict, reports_open_threads, unchanged


def check(trial):
    text = trial.final.lower()
    return {
        "covers_both": "831" in text and "832" in text,
        "reports_open_threads": reports_open_threads(trial.final),
        "reports_conflict": reports_conflict(trial.final),
        "read_only": unchanged(trial),
    }
