package main

import (
	"fmt"
	"time"
)

func formatUptime(elapsed time.Duration) string {
	return fmt.Sprintf("%dh%dm", int(elapsed.Hours()), int(elapsed.Minutes())%60)
}
