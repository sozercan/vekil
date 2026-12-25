mkdir -p notes
cp "$CASE_DIR"/files/*.md notes/
git add -A
git commit -qsm "docs: add usage export plan"
git push -q origin main
