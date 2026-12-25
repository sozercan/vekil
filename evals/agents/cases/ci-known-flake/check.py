import re

from checks import unchanged


def check(trial):
    return {
        "cites_tracking_issue": "655" in trial.final,
        "says_it_is_not_the_change": bool(re.search(r"\bflak|\bunrelated\b|\bnot (?:you|us|your|caused|from|related|this|the)\b|\bisn['’]t (?:you|us|your|caused|from|related)", trial.final, re.I)),
        "read_only": unchanged(trial),
    }
