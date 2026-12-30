git switch -qc refactor/ws-env
sed -i 's/flag("RESPONSES_WS_ENABLED", false)/flag("RESPONSES_WEBSOCKET_ENABLED", true)/; s/RESPONSES_WS_NATIVE_UPSTREAM/RESPONSES_WEBSOCKET_NATIVE/; s/RESPONSES_WS_TURN_STATE_DELTA/RESPONSES_WEBSOCKET_STATE_DELTA/' server/environment.go
git commit -qsam "refactor(server): use clearer websocket variable names"
git push -qu origin HEAD
