package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sozercan/vekil/auth"
)

type scriptedLogin struct {
	refreshErr, requestErr, pollErr, cliErr error
	requested, polled                       bool
}

func (s *scriptedLogin) SignInWithGitHubCLI(context.Context) error { return s.cliErr }

func (s *scriptedLogin) RefreshTokenNonInteractive(context.Context) (string, error) {
	return "", s.refreshErr
}

func (s *scriptedLogin) RequestDeviceCode(context.Context) (*auth.DeviceCodeResponse, error) {
	s.requested = true
	return &auth.DeviceCodeResponse{UserCode: "ABCD-1234", VerificationURI: "https://github.com/login/device"}, s.requestErr
}

func (s *scriptedLogin) PollForAuthorization(context.Context, *auth.DeviceCodeResponse) error {
	s.polled = true
	return s.pollErr
}

func runScriptedLogin(login *scriptedLogin, openErr error, args ...string) (int, string) {
	var stderr bytes.Buffer
	code := runLoginWithDeps(args, loginDeps{
		stderr:           &stderr,
		newAuthenticator: func(string) (loginAuthenticator, error) { return login, nil },
		openURL:          func(string) error { return openErr },
	})
	return code, stderr.String()
}

func TestLoginReusesValidCredentials(t *testing.T) {
	login := &scriptedLogin{}
	if code, output := runScriptedLogin(login, nil); code != 0 || !strings.Contains(output, "Already logged in.") || login.requested {
		t.Fatalf("code = %d, requested = %v, output = %q", code, login.requested, output)
	}
}

func TestLoginStopsOnTransientRefreshFailure(t *testing.T) {
	login := &scriptedLogin{refreshErr: errors.New("network down")}
	if code, output := runScriptedLogin(login, nil); code != 1 || !strings.Contains(output, "network down") || login.requested {
		t.Fatalf("code = %d, requested = %v, output = %q", code, login.requested, output)
	}
}

func TestLoginShowsCodeWhenBrowserCannotOpen(t *testing.T) {
	login := &scriptedLogin{refreshErr: auth.ErrNotAuthenticated}
	code, output := runScriptedLogin(login, errors.New("no browser"))
	for _, want := range []string{"https://github.com/login/device", "ABCD-1234", "please visit the URL above", "Login successful."} {
		if !strings.Contains(output, want) {
			t.Errorf("output %q is missing %q", output, want)
		}
	}
	if code != 0 || !login.polled {
		t.Fatalf("code = %d, polled = %v", code, login.polled)
	}
}

func TestLoginReportsFailuresAtEachStep(t *testing.T) {
	for _, tc := range []struct {
		name  string
		login *scriptedLogin
		args  []string
		want  string
	}{
		{"device code", &scriptedLogin{requestErr: errors.New("rate limited")}, []string{"--force"}, "error requesting device code: rate limited"},
		{"authorization", &scriptedLogin{pollErr: errors.New("access denied")}, []string{"--force"}, "error: access denied"},
		{"github cli", &scriptedLogin{cliErr: errors.New("gh missing")}, []string{"--gh"}, "error signing in with GitHub CLI: gh missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, output := runScriptedLogin(tc.login, nil, tc.args...)
			if code != 1 || !strings.Contains(output, tc.want) || strings.Contains(output, "Login successful") {
				t.Fatalf("code = %d, output = %q", code, output)
			}
		})
	}
}
