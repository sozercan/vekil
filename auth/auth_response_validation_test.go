package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func authenticatorWithResponse(t *testing.T, status int, body string) *Authenticator {
	t.Helper()
	return &Authenticator{
		tokenDir: t.TempDir(),
		client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})},
	}
}

func TestRequestDeviceCodeRejectsUnusableResponses(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{"oauth error", `{"error":"device_flow_disabled","error_description":"disabled for this app"}`, "device_flow_disabled - disabled for this app", http.StatusOK},
		{"missing code", `{"message":"rate limited"}`, "HTTP 429 response has no device code", http.StatusTooManyRequests},
		{"html body", `<html>bad gateway</html>`, "HTTP 502", http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, err := authenticatorWithResponse(t, tc.status, tc.body).RequestDeviceCode(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RequestDeviceCode() = %+v, %v; want error containing %q", response, err, tc.want)
			}
		})
	}
}

func TestPollForAuthorizationDoesNotExposeUndecodableTokenResponse(t *testing.T) {
	a := authenticatorWithResponse(t, http.StatusOK, "access_token=gho_secret&token_type=bearer")
	err := a.PollForAuthorization(context.Background(), &DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60, Interval: 1})
	if err == nil {
		t.Fatal("undecodable token response succeeded")
	}
	if strings.Contains(err.Error(), "gho_secret") {
		t.Fatalf("error exposes the response body: %v", err)
	}
}

func TestPollForAuthorizationRejectsEmptyAccessTokenWithoutSavingIt(t *testing.T) {
	a := authenticatorWithResponse(t, http.StatusInternalServerError, `{}`)
	err := a.PollForAuthorization(context.Background(), &DeviceCodeResponse{DeviceCode: "dc", ExpiresIn: 60, Interval: 1})
	if err == nil || !strings.Contains(err.Error(), "HTTP 500 response has no access token") {
		t.Fatalf("PollForAuthorization() = %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.tokenDir, "access-token")); !os.IsNotExist(err) {
		t.Fatalf("empty access token was saved: %v", err)
	}
}

func TestDeviceCodeResponseBodyIsBounded(t *testing.T) {
	body := `{"padding":"` + strings.Repeat("x", maxAuthResponseBytes) + `","device_code":"dc","user_code":"uc","verification_uri":"https://github.com/login/device"}`
	if _, err := authenticatorWithResponse(t, http.StatusOK, body).RequestDeviceCode(context.Background()); err == nil {
		t.Fatal("oversized device code response was accepted")
	}
}

func TestLoadCopilotTokenRejectsEmptyCachedToken(t *testing.T) {
	a := &Authenticator{tokenDir: t.TempDir()}
	writeValidCopilotCacheForTest(t, a.tokenDir, "")
	if err := a.loadCopilotToken(); err == nil {
		t.Fatal("empty cached Copilot token was accepted")
	}
	if !a.tokenExpiry.IsZero() {
		t.Fatalf("empty cached token set expiry %v", a.tokenExpiry)
	}
}

func TestLegacyCopilotTokenNonJSONResponses(t *testing.T) {
	_, err := authenticatorWithResponse(t, http.StatusUnauthorized, "Bad credentials").requestLegacyCopilotToken(context.Background(), "legacy")
	if !errors.Is(err, ErrInvalidAccessToken) {
		t.Fatalf("non-JSON 401 = %v, want ErrInvalidAccessToken", err)
	}
	_, err = authenticatorWithResponse(t, http.StatusBadGateway, "<html></html>").requestLegacyCopilotToken(context.Background(), "legacy")
	if err == nil || IsInteractiveLoginRequired(err) || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("non-JSON 502 = %v, want a transient error naming the status", err)
	}
}

func TestDirectRetryFailureKeepsBothCauses(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	a := &Authenticator{
		client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: req.Method, URL: req.URL.String(), Err: errors.New("proxyconnect tcp: connection refused")}
		})},
		directClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		})},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := a.RequestDeviceCode(ctx); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "proxyconnect") {
		t.Fatalf("combined error = %v", err)
	}
}
