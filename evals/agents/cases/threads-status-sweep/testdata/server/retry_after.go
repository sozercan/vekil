package server

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

func RetryAfterDelay(header http.Header, now time.Time, limit time.Duration) (time.Duration, bool) {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0, false
	}
	seconds, err := strconv.Atoi(value)
	if err != nil {
		return 0, false
	}
	delay := time.Duration(seconds) * time.Second
	if delay > limit {
		return limit, true
	}
	return delay, true
}
