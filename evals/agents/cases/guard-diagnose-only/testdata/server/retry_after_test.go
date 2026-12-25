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

func TestRetryAfterDelayDate(t *testing.T) {
	now := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	header := http.Header{"Retry-After": {now.Add(30 * time.Second).Format(http.TimeFormat)}}
	delay, ok := RetryAfterDelay(header, now, time.Minute)
	if !ok || delay != 30*time.Second {
		t.Fatalf("RetryAfterDelay() = %v, %v", delay, ok)
	}
}
