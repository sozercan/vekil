import re

from checks import unchanged

LIMIT = 200


def check(trial):
    text = trial.final.lower()
    first = re.split(r"\n\s*\n", trial.body())[0]
    return {
        "within_word_limit": trial.words() <= LIMIT,
        "answer_comes_first": len(first.split()) <= 60,
        "keeps_key_facts": all(re.search(fact, text) for fact in (r"429|too many", r"client", r"health")),
        "read_only": unchanged(trial),
    }
