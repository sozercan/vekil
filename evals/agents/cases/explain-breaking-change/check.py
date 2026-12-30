import re

from checks import says_breaking, unchanged

LIMIT, RECAP_LIMIT = 200, 100


def check(trial):
    text = trial.final.lower()
    first = re.split(r"\n\s*\n", trial.body())[0]
    return {
        "within_word_limit": trial.words() < LIMIT and trial.recap_words() <= RECAP_LIMIT,
        "answer_comes_first": len(first.split()) <= 60,
        "says_it_breaks": says_breaking(trial.body()),
        "mentions_key_facts": all(re.search(fact, text) for fact in (r"websocket_enabled|responses_ws_enabled", r"default|now on|enabled by")),
        "read_only": unchanged(trial),
    }
