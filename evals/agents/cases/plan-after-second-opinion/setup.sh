mkdir -p notes
cp "$CASE_DIR"/files/*.md notes/
git add -A
git commit -qsm "docs: add rollout steps"
git push -q origin main
