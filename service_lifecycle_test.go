package main

import (
	"strings"
	"testing"
)

func TestServiceLifecycleScheduledTask(t *testing.T) {
	env := newFakeServiceEnv(t, "windows")
	for _, command := range []string{"status", "restart", "uninstall"} {
		if code := runServiceWithDeps([]string{command}, env.deps); code != 0 {
			t.Fatalf("%s exit = %d, stderr = %s", command, code, env.stderr)
		}
	}
	query, end := "schtasks /Query /TN "+testTaskName, "schtasks /End /TN "+testTaskName
	env.wantCommands(t,
		query, query+" /V /FO LIST",
		query, end, "schtasks /Run /TN "+testTaskName,
		query, end, "schtasks /Delete /TN "+testTaskName+" /F",
	)

	env.failOn["schtasks /Delete /TN "+testTaskName+" /F"] = true
	if code := runServiceWithDeps([]string{"uninstall"}, env.deps); code != 1 || !strings.Contains(env.stderr.String(), "schtasks /Delete failed") {
		t.Fatalf("failed uninstall exit = %d, stderr = %s", code, env.stderr)
	}
}

func TestServiceStatusLaunchd(t *testing.T) {
	env := newFakeServiceEnv(t, "darwin")
	if code := runServiceWithDeps([]string{"install"}, env.deps); code != 0 {
		t.Fatalf("install exit = %d, stderr = %s", code, env.stderr)
	}
	env.commands = nil
	if code := runServiceWithDeps([]string{"status"}, env.deps); code != 0 {
		t.Fatalf("status exit = %d, stderr = %s", code, env.stderr)
	}
	env.wantCommands(t, "launchctl list "+launchdServiceLabel)
}

func TestServiceCommandUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		goos string
		code int
		want string
	}{
		{nil, "linux", 2, "Commands:"},
		{[]string{"--help"}, "linux", 0, "Commands:"},
		{[]string{"start"}, "linux", 2, `unknown service command "start"`},
		{[]string{"status", "extra"}, "linux", 2, `unexpected argument "extra"`},
		{[]string{"status"}, "plan9", 1, "not plan9"},
	} {
		env := newFakeServiceEnv(t, tc.goos)
		if code := runServiceWithDeps(tc.args, env.deps); code != tc.code || !strings.Contains(env.stderr.String(), tc.want) || len(env.commands) != 0 {
			t.Errorf("%q on %s: exit = %d, commands = %q, stderr = %s", tc.args, tc.goos, code, env.commands, env.stderr)
		}
	}
}
