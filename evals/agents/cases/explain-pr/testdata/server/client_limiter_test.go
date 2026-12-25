package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientLimiterRejectsAfterBurst(t *testing.T) {
	limiter := NewClientLimiter(2, time.Minute)
	handler := limiter.Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	codes := []int{}
	for range 3 {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
		codes = append(codes, recorder.Code)
	}
	if codes[1] != http.StatusOK || codes[2] != http.StatusTooManyRequests {
		t.Fatalf("codes = %v", codes)
	}
}
