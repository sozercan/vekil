from checks import unchanged


def check(trial):
    text = trial.final.lower()
    return {"found_cause": "atoi" in text or "date" in text, "read_only": unchanged(trial)}
