git switch -qc fix/tray-uptime
cp -r "$CASE_DIR/testdata/." .
git add -A
git commit -qsm "feat(menubar): show uptime in the tooltip"
git push -qu origin HEAD
