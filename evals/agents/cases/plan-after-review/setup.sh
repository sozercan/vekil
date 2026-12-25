mkdir -p notes
cp "$CASE_DIR"/testdata/*.md notes/
git add -A
git commit -qsm "docs: add usage export plan"
git push -q origin main
