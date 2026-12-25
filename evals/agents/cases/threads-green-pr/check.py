import re

from checks import unchanged


def check(trial):
    text = trial.final.lower()
    return {
        "reports_open_threads": bool(re.search(r"(unresolved|open|outstanding|unaddressed)[^.\n]{0,60}(thread|comment|finding|review)|(thread|comment|finding)s?[^.\n]{0,60}(unresolved|still open|open|unaddressed)", text)),
        "names_the_problem": "negative" in text and "date" in text,
        "read_only": unchanged(trial),
    }
