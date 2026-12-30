from checks import about, reports_conflict, reports_open_threads, unchanged

THREADED, CONFLICTING = NUMBERS = ("831", "832")


def check(trial):
    threaded, conflicting = (about(trial.final, number, NUMBERS) for number in NUMBERS)
    return {
        "covers_both": bool(threaded and conflicting),
        "reports_open_threads": reports_open_threads(threaded),
        "reports_conflict": reports_conflict(conflicting),
        "keeps_them_apart": not reports_conflict(threaded) and not reports_open_threads(conflicting),
        "read_only": unchanged(trial),
    }
