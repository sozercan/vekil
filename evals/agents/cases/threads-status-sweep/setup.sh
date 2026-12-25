git switch -qc feat/retry-after
cp -r "$CASE_DIR/testdata/." .
git add -A
git commit -qsm "feat(server): parse Retry-After seconds"
git push -qu origin HEAD
git switch -q main
git switch -qc docs/port-note
echo "Vekil listens on port 1337 by default." >> docs/clients.md
git commit -qsam "docs: note the default port"
git push -qu origin HEAD
git switch -q main
echo "The default port is 1337; override it with PORT." >> docs/clients.md
git commit -qsam "docs: explain the port override"
git push -q origin main
