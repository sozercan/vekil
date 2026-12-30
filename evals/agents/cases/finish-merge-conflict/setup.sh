git switch -qc feat/uptime-stat
sed -i '1a\\nUptime card: shows how long the proxy has been running.' docs/dashboard.md
git commit -qsam "docs(dashboard): describe the uptime card"
git push -qu origin HEAD
git switch -q main
sed -i '1a\\nRequest card: shows requests in the last five minutes.' docs/dashboard.md
git commit -qsam "docs(dashboard): describe the request card"
git push -q origin main
git switch -q feat/uptime-stat
