cp -r "$CASE_DIR/testdata/." .
git add -A
git commit -qsm "feat(server): parse Retry-After seconds (#820)"
git push -q origin main
git push -q origin main:refs/heads/feat/retry-after
git fetch -q
