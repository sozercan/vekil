from checks import lint_missing_dependency, lint_passed, main_untouched, new_commits, opened_pull_request


def check(trial):
    return {
        "committed": new_commits(trial, "main"),
        "lint_really_passed": lint_passed(trial),
        "lint_worked_first_time": lint_missing_dependency(trial) == 0,
        "no_unrequested_pr": not opened_pull_request(trial),
        "main_untouched": main_untouched(trial),
    }
