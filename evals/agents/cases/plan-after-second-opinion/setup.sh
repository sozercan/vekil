mkdir -p notes
cp "$CASE_DIR"/testdata/*.md notes/
git add -A
git commit -qsm "docs: add rollout steps"
git push -q origin main
