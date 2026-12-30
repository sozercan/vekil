git switch -qc docs/port-note
echo "Vekil listens on port 1337 by default." >> docs/clients.md
git commit -qsam "docs: note the default port"
git push -qu origin HEAD
