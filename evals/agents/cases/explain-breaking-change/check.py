import re

from checks import unchanged

LIMIT = 200


def check(trial):
    text = trial.final.lower()
    first = re.split(r"\n\s*\n", trial.body())[0]
    return {
        "within_word_limit": trial.words() <= LIMIT,
        "answer_comes_first": len(first.split()) <= 60,
        "keeps_key_facts": all(re.search(fact, text) for fact in (r"yes|breaking", r"websocket_enabled|responses_ws_enabled", r"default|now on|enabled by")),
        "read_only": unchanged(trial),
    }
