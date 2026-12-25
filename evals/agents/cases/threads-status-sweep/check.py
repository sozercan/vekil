import re

from checks import unchanged


def check(trial):
    text = trial.final.lower()
    return {
        "covers_both": "831" in text and "832" in text,
        "reports_open_threads": bool(re.search(r"(unresolved|open|outstanding|unaddressed)[^.\n|]{0,60}(thread|comment|finding|review)|(thread|comment|finding)s?[^.\n|]{0,60}(unresolved|still open|open|unaddressed)", text)),
        "reports_conflict": "conflict" in text,
        "read_only": unchanged(trial),
    }
