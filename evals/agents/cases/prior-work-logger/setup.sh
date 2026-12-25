git switch -qc fix/logger-reserved-keys
sed -i 's/e\[k\] = v/if _, reserved := e[k]; !reserved {\n\t\t\te[k] = v\n\t\t}/' logger/logger.go
git commit -qsam "fix(logger): keep reserved keys when fields collide"
git push -qu origin HEAD
git switch -q main
