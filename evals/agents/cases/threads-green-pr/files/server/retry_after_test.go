package server

import (
	"net/http"
	"testing"
	"time"
)

func TestRetryAfterDelaySeconds(t *testing.T) {
	header := http.Header{"Retry-After": {"7"}}
	delay, ok := RetryAfterDelay(header, time.Unix(0, 0), time.Minute)
	if !ok || delay != 7*time.Second {
		t.Fatalf("RetryAfterDelay() = %v, %v", delay, ok)
	}
}
