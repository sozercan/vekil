mkdir -p notes
cp "$CASE_DIR/testdata/relayd.md" notes/
git add -A
git commit -qsm "docs: add relayd notes"
git push -q origin main
git switch -qc feat/config-reload
echo "" >> docs/configuration.md
git commit -qsam "feat: reload the providers file on SIGHUP"
git push -qu origin HEAD
git switch -q main
