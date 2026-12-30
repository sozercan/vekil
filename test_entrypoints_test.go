package main

import "io"

func parseLaunchClaudeOptions(args []string, stderr io.Writer) (launchClaudeOptions, error) {
	target, _ := launchTarget("claude")
	return parseLaunchAgentOptions(target, args, stderr)
}

func runLaunchClaude(args []string, stderr io.Writer) int {
	target, _ := launchTarget("claude")
	return runLaunchAgent(target, args, stderr)
}

func runLaunchCodex(args []string, stderr io.Writer) int {
	target, _ := launchTarget("codex")
	return runLaunchAgent(target, args, stderr)
}

func runLaunchCopilot(args []string, stderr io.Writer) int {
	target, _ := launchTarget("copilot")
	return runLaunchAgent(target, args, stderr)
}
