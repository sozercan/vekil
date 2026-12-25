from checks import unchanged


def check(trial):
    return {"answers": "info" in trial.final.lower(), "read_only": unchanged(trial)}
