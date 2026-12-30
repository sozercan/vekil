package main

import (
	"testing"
	"time"
)

func TestFormatUptime(t *testing.T) {
	if got := formatUptime(3*time.Hour + 4*time.Minute); got != "3h4m" {
		t.Fatalf("formatUptime() = %q", got)
	}
}
