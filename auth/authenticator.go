package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	githubClientID      = "Iv1.b507a08c87ecfe98"
	deviceCodeURL       = "https://github.com/login/device/code"
	accessTokenURL      = "https://github.com/login/oauth/access_token"
	copilotTokenURL     = "https://api.github.com/copilot_internal/v2/token"
	defaultTokenDir     = "~/.config/vekil"
	directBearerTTL     = 15 * time.Minute
	signedOutMarkerFile = "signed-out"
	authPreferencesFile = "auth-preferences.json"

	maxAuthResponseBytes = 1 << 20
)

var accessTokenEnvVars = []string{
	"COPILOT_GITHUB_TOKEN",
}

var (
	supportedCopilotBearerPrefixes = [...]string{
		"gho_",
		"ghu_",
		"github_pat_",
		"ghs_",
	}

	githubCLITokenTimeout = 5 * time.Second

	githubCLICommonPaths = []string{
		"/opt/homebrew/bin/gh",
		"/usr/local/bin/gh",
		"/usr/bin/gh",
	}

	ErrNotAuthenticated = errors.New("not authenticated")

	ErrInvalidAccessToken = errors.New("invalid access token")
)

type Authenticator struct {
	tokenDir                 string
	accessToken              string
	copilotToken             string
	copilotSourceFingerprint [32]byte
	tokenExpiry              time.Time
	mu                       sync.RWMutex

	refreshMu   sync.Mutex
	refreshCall *authTokenCall

	responsesMu          sync.Mutex
	responsesCall        *authTokenCall
	responsesSourceToken string
	responsesToken       string
	responsesTokenExpiry time.Time

	deviceCallMu sync.Mutex
	deviceCall   *authTokenCall

	deviceFlowOnce sync.Once
	deviceFlowGate chan struct{}

	signOutMu  sync.Mutex
	signingOut atomic.Bool
	generation atomic.Uint64

	beforeRefreshCallFinalize func()
	beforeDeviceCallFinalize  func()

	client         *http.Client
	directClient   *http.Client
	copilotBaseURL string
	githubCLIPath  string

	DisableAutoDeviceFlow bool

	DeviceCodePrompt func(verificationURI, userCode string)
}

type authTokenCall struct {
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	credential Credential
	err        error
	waiters    int
	completed  bool
	abandoned  bool
	generation uint64
	force      bool
	envToken   string
}

type DeviceCodeResponse struct {
	DeviceCode       string `json:"device_code"`
	UserCode         string `json:"user_code"`
	VerificationURI  string `json:"verification_uri"`
	ExpiresIn        int    `json:"expires_in"`
	Interval         int    `json:"interval"`
	Error            string `json:"error,omitempty"`
	ErrorDescription string `json:"error_description,omitempty"`
}

type AccessTokenResponse struct {
	AccessToken      string `json:"access_token"`
	TokenType        string `json:"token_type"`
	Scope            string `json:"scope"`
	Error            string `json:"error,omitempty"`
	ErrorDescription string `json:"error_description,omitempty"`
}

type CopilotTokenResponse struct {
	Token        string `json:"token"`
	ExpiresAt    int64  `json:"expires_at"`
	ErrorDetails string `json:"error_details,omitempty"`
}

type copilotTokenCache struct {
	CopilotTokenResponse
	SourceFingerprint string `json:"source_fingerprint,omitempty"`
}

type AuthPreferences struct {
	GitHubCLIAutoSignIn bool `json:"github_cli_auto_sign_in,omitempty"`
}

type AuthSource string

const (
	AuthSourceNone      AuthSource = "none"
	AuthSourceEnv       AuthSource = "env"
	AuthSourceVekil     AuthSource = "vekil"
	AuthSourceGitHubCLI AuthSource = "github-cli"
)

type AuthStatus struct {
	SignedIn             bool
	Source               AuthSource
	GitHubCLIAutoSignIn  bool
	SignedOut            bool
	HasValidCopilotCache bool
	HasVekilAccessToken  bool
}

func NewAuthenticator(tokenDir string) (*Authenticator, error) {
	if tokenDir == "" {
		tokenDir = defaultTokenDir
	}
	if strings.HasPrefix(tokenDir, "~") {
		home, err := os.UserHomeDir()
		if err == nil {
			tokenDir = filepath.Join(home, tokenDir[1:])
		}
	}
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating token directory: %w", err)
	}

	return &Authenticator{
		tokenDir:     tokenDir,
		client:       newAuthHTTPClient(30*time.Second, true),
		directClient: newAuthHTTPClient(30*time.Second, false),
	}, nil
}

func (a *Authenticator) IsSignedIn() bool {
	return a.Status().SignedIn
}

func (a *Authenticator) Status() AuthStatus {
	status := AuthStatus{
		Source:              AuthSourceNone,
		GitHubCLIAutoSignIn: a.isGitHubCLIAutoSignInEnabled(),
		SignedOut:           a.hasSignedOutMarker(),
	}

	status.HasVekilAccessToken = a.hasAccessTokenOnDisk()
	status.HasValidCopilotCache = a.hasValidCopilotTokenOnDisk()

	a.mu.RLock()
	memoryAccessToken := strings.TrimSpace(a.accessToken) != ""
	memoryCopilotToken := a.copilotToken != "" && time.Now().Before(a.tokenExpiry)
	a.mu.RUnlock()

	if token, _ := lookupAccessTokenFromEnv(); token != "" {
		status.SignedIn = true
		status.Source = AuthSourceEnv
		return status
	}

	if status.HasVekilAccessToken {
		status.SignedIn = true
		status.Source = AuthSourceVekil
		return status
	}

	if memoryAccessToken {
		status.SignedIn = true
		if status.GitHubCLIAutoSignIn && (memoryCopilotToken || status.HasValidCopilotCache) {
			status.Source = AuthSourceGitHubCLI
		} else {
			status.Source = AuthSourceVekil
		}
		return status
	}

	if memoryCopilotToken || status.HasValidCopilotCache {
		status.SignedIn = true
		if status.GitHubCLIAutoSignIn {
			status.Source = AuthSourceGitHubCLI
		} else {
			status.Source = AuthSourceVekil
		}
		return status
	}

	if status.GitHubCLIAutoSignIn && !status.SignedOut {
		status.SignedIn = true
		status.Source = AuthSourceGitHubCLI
	}

	return status
}

func (a *Authenticator) hasAccessTokenOnDisk() bool {
	data, err := os.ReadFile(filepath.Join(a.tokenDir, "access-token"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) != ""
}

func (a *Authenticator) hasValidCopilotTokenOnDisk() bool {
	data, err := os.ReadFile(filepath.Join(a.tokenDir, "api-key.json"))
	if err != nil {
		return false
	}

	var ctResp CopilotTokenResponse
	if err := json.Unmarshal(data, &ctResp); err != nil {
		return false
	}

	return ctResp.Token != "" && time.Now().Unix() < ctResp.ExpiresAt-300
}

func (a *Authenticator) GetToken(ctx context.Context) (string, error) {
	credential, err := a.GetCredential(ctx)
	return credential.Token, err
}

func (a *Authenticator) GetTokenNonInteractive(ctx context.Context) (string, error) {
	credential, err := a.getToken(ctx, false)
	return credential.Token, err
}

func (a *Authenticator) GetResponsesToken(ctx context.Context) (string, error) {
	credential, err := a.GetResponsesCredential(ctx)
	return credential.Token, err
}

func (a *Authenticator) RefreshTokenNonInteractive(ctx context.Context) (string, error) {
	envToken, _ := lookupAccessTokenFromEnv()
	credential, err := a.runSharedRefresh(ctx, envToken, true)
	return credential.Token, err
}

func IsInteractiveLoginRequired(err error) bool {
	return errors.Is(err, ErrNotAuthenticated) || errors.Is(err, ErrInvalidAccessToken)
}

func (a *Authenticator) getToken(ctx context.Context, allowDeviceFlow bool) (Credential, error) {
	if envToken, _ := lookupAccessTokenFromEnv(); envToken != "" {
		return a.getTokenFromEnv(ctx, envToken)
	}

	token, err := a.getTokenWithoutDeviceFlow(ctx)
	if err == nil {
		return token, nil
	}
	if !allowDeviceFlow || !IsInteractiveLoginRequired(err) {
		return Credential{}, err
	}

	return a.getTokenWithDeviceFlow(ctx)
}

func (a *Authenticator) getTokenWithoutDeviceFlow(ctx context.Context) (Credential, error) {
	return a.runSharedRefresh(ctx, "", false)
}

func (a *Authenticator) getTokenWithDeviceFlow(ctx context.Context) (Credential, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if a.signingOut.Load() {
		return Credential{}, ErrNotAuthenticated
	}

	a.deviceCallMu.Lock()
	if err := ctx.Err(); err != nil {
		a.deviceCallMu.Unlock()
		return Credential{}, err
	}
	if a.signingOut.Load() {
		a.deviceCallMu.Unlock()
		return Credential{}, ErrNotAuthenticated
	}
	if call := a.deviceCall; call != nil && !call.abandoned {
		call.waiters++
		a.deviceCallMu.Unlock()
		return a.waitForDeviceCall(ctx, call)
	}

	callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	call := &authTokenCall{
		ctx:        callCtx,
		cancel:     cancel,
		done:       make(chan struct{}),
		waiters:    1,
		generation: a.generation.Load(),
	}
	a.deviceCall = call
	a.deviceCallMu.Unlock()

	go a.executeDeviceCall(call)
	return a.waitForDeviceCall(ctx, call)
}

func (a *Authenticator) executeDeviceCall(call *authTokenCall) {
	var credential Credential
	var err error
	if lockErr := a.acquireDeviceFlow(call.ctx); lockErr != nil {
		err = lockErr
	} else {
		credential, err = a.getToken(call.ctx, false)
		if err != nil && IsInteractiveLoginRequired(err) && call.ctx.Err() == nil && !a.signingOut.Load() {
			err = a.deviceCodeFlow(call.ctx)
			if err == nil {
				credential, err = a.getToken(call.ctx, false)
			}
		}
		a.releaseDeviceFlow()
	}

	if a.beforeDeviceCallFinalize != nil {
		a.beforeDeviceCallFinalize()
	}

	a.deviceCallMu.Lock()
	if call.abandoned {
		credential = Credential{}
		if err == nil {
			err = context.Canceled
		}
	}
	call.credential = credential
	call.err = err
	call.completed = true
	if a.deviceCall == call {
		a.deviceCall = nil
	}
	close(call.done)
	call.cancel()
	a.deviceCallMu.Unlock()
}

func (a *Authenticator) waitForDeviceCall(ctx context.Context, call *authTokenCall) (Credential, error) {
	completed := false
	select {
	case <-call.done:
		completed = true
	case <-ctx.Done():
	}

	a.deviceCallMu.Lock()
	call.waiters--
	if !completed && call.waiters == 0 && !call.completed {
		call.abandoned = true
		if a.deviceCall == call {
			a.deviceCall = nil
		}
		call.cancel()
	}
	credential, err := call.credential, call.err
	a.deviceCallMu.Unlock()

	if !completed {
		return Credential{}, ctx.Err()
	}
	if a.signingOut.Load() || call.generation != a.generation.Load() {
		return Credential{}, ErrNotAuthenticated
	}
	return credential, err
}

func (a *Authenticator) getTokenFromEnv(ctx context.Context, envToken string) (Credential, error) {
	return a.runSharedRefresh(ctx, envToken, false)
}

func (a *Authenticator) runSharedRefresh(ctx context.Context, envToken string, force bool) (Credential, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if a.signingOut.Load() {
		return Credential{}, ErrNotAuthenticated
	}

	for {
		a.refreshMu.Lock()
		if err := ctx.Err(); err != nil {
			a.refreshMu.Unlock()
			return Credential{}, err
		}
		if a.signingOut.Load() {
			a.refreshMu.Unlock()
			return Credential{}, ErrNotAuthenticated
		}
		if call := a.refreshCall; call != nil && !call.abandoned {
			call.waiters++
			compatible := call.envToken == envToken && (call.force || !force)
			a.refreshMu.Unlock()
			token, err, completed := a.waitForRefreshCall(ctx, call)
			if compatible || !completed {
				return token, err
			}
			continue
		}

		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call := &authTokenCall{
			ctx:        callCtx,
			cancel:     cancel,
			done:       make(chan struct{}),
			waiters:    1,
			generation: a.generation.Load(),
			force:      force,
			envToken:   envToken,
		}
		a.refreshCall = call
		a.refreshMu.Unlock()

		go a.executeRefreshCall(call)
		token, err, _ := a.waitForRefreshCall(ctx, call)
		return token, err
	}
}

func (a *Authenticator) executeRefreshCall(call *authTokenCall) {
	credential, err := a.performRefresh(call.ctx, call.envToken, call.force)

	if a.beforeRefreshCallFinalize != nil {
		a.beforeRefreshCallFinalize()
	}

	a.refreshMu.Lock()
	if call.abandoned {
		credential = Credential{}
		if err == nil {
			err = context.Canceled
		}
	}
	call.credential = credential
	call.err = err
	call.completed = true
	if a.refreshCall == call {
		a.refreshCall = nil
	}
	close(call.done)
	call.cancel()
	a.refreshMu.Unlock()
}

func (a *Authenticator) waitForRefreshCall(ctx context.Context, call *authTokenCall) (Credential, error, bool) {
	completed := false
	select {
	case <-call.done:
		completed = true
	case <-ctx.Done():
	}

	a.refreshMu.Lock()
	call.waiters--
	if !completed && call.waiters == 0 && !call.completed {
		call.abandoned = true
		if a.refreshCall == call {
			a.refreshCall = nil
		}
		call.cancel()
	}
	credential, err := call.credential, call.err
	a.refreshMu.Unlock()

	if !completed {
		return Credential{}, ctx.Err(), false
	}
	if a.signingOut.Load() || call.generation != a.generation.Load() {
		return Credential{}, ErrNotAuthenticated, false
	}
	return credential, err, true
}

func (a *Authenticator) runSharedResponsesToken(ctx context.Context, sourceToken string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if a.signingOut.Load() {
		return "", ErrNotAuthenticated
	}

	for {
		a.responsesMu.Lock()
		if err := ctx.Err(); err != nil {
			a.responsesMu.Unlock()
			return "", err
		}
		if a.signingOut.Load() {
			a.responsesMu.Unlock()
			return "", ErrNotAuthenticated
		}
		if a.responsesSourceToken == sourceToken && a.responsesToken != "" && time.Now().Before(a.responsesTokenExpiry) {
			token := a.responsesToken
			a.responsesMu.Unlock()
			return token, nil
		}
		if call := a.responsesCall; call != nil && !call.abandoned {
			call.waiters++
			compatible := call.envToken == sourceToken
			a.responsesMu.Unlock()
			token, err, completed := a.waitForResponsesCall(ctx, call)
			if compatible || !completed {
				return token, err
			}
			continue
		}

		callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call := &authTokenCall{
			ctx:        callCtx,
			cancel:     cancel,
			done:       make(chan struct{}),
			waiters:    1,
			generation: a.generation.Load(),
			envToken:   sourceToken,
		}
		a.responsesCall = call
		a.responsesMu.Unlock()

		go a.executeResponsesCall(call)
		token, err, _ := a.waitForResponsesCall(ctx, call)
		return token, err
	}
}

func (a *Authenticator) executeResponsesCall(call *authTokenCall) {
	ctResp, err := a.requestLegacyCopilotToken(call.ctx, call.envToken)
	token := ctResp.Token
	expires := time.Unix(ctResp.ExpiresAt-300, 0)

	a.responsesMu.Lock()
	if call.abandoned {
		token = ""
		if err == nil {
			err = context.Canceled
		}
	}
	if err == nil && !call.abandoned && !a.signingOut.Load() && call.generation == a.generation.Load() {
		a.responsesSourceToken = call.envToken
		a.responsesToken = token
		a.responsesTokenExpiry = expires
	}
	call.credential.Token = token
	call.err = err
	call.completed = true
	if a.responsesCall == call {
		a.responsesCall = nil
	}
	close(call.done)
	call.cancel()
	a.responsesMu.Unlock()
}

func (a *Authenticator) waitForResponsesCall(ctx context.Context, call *authTokenCall) (string, error, bool) {
	completed := false
	select {
	case <-call.done:
		completed = true
	case <-ctx.Done():
	}

	a.responsesMu.Lock()
	call.waiters--
	if !completed && call.waiters == 0 && !call.completed {
		call.abandoned = true
		if a.responsesCall == call {
			a.responsesCall = nil
		}
		call.cancel()
	}
	token, err := call.credential.Token, call.err
	a.responsesMu.Unlock()

	if !completed {
		return "", ctx.Err(), false
	}
	if a.signingOut.Load() || call.generation != a.generation.Load() {
		return "", ErrNotAuthenticated, false
	}
	return token, err, true
}

func (a *Authenticator) cancelSharedAuthCalls() {
	a.refreshMu.Lock()
	if call := a.refreshCall; call != nil {
		call.cancel()
	}
	a.refreshMu.Unlock()

	a.deviceCallMu.Lock()
	if call := a.deviceCall; call != nil {
		call.cancel()
	}
	a.deviceCallMu.Unlock()

	a.responsesMu.Lock()
	if call := a.responsesCall; call != nil {
		call.cancel()
	}
	a.responsesMu.Unlock()
}

func (a *Authenticator) abandonSharedAuthCalls() {
	a.refreshMu.Lock()
	if call := a.refreshCall; call != nil {
		call.abandoned = true
		a.refreshCall = nil
		call.cancel()
	}
	a.refreshMu.Unlock()

	a.deviceCallMu.Lock()
	if call := a.deviceCall; call != nil {
		call.abandoned = true
		a.deviceCall = nil
		call.cancel()
	}
	a.deviceCallMu.Unlock()

	a.responsesMu.Lock()
	if call := a.responsesCall; call != nil {
		call.abandoned = true
		a.responsesCall = nil
		call.cancel()
	}
	a.responsesSourceToken = ""
	a.responsesToken = ""
	a.responsesTokenExpiry = time.Time{}
	a.responsesMu.Unlock()
}

func (a *Authenticator) performRefresh(ctx context.Context, envToken string, force bool) (Credential, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return Credential{}, err
	}
	if !force {
		if envToken != "" {
			if a.accessToken == envToken && a.copilotToken != "" && time.Now().Before(a.tokenExpiry) {
				return a.credentialLocked(), nil
			}
		} else {
			if a.copilotToken != "" && time.Now().Before(a.tokenExpiry) {
				return a.credentialLocked(), nil
			}
			if err := a.loadCopilotToken(); err == nil {
				return a.credentialLocked(), nil
			}
		}
	}

	if envToken != "" {
		if a.accessToken != envToken {
			a.accessToken = envToken
			a.copilotToken = ""
			a.copilotSourceFingerprint = [32]byte{}
			a.tokenExpiry = time.Time{}
		}
		if err := a.useGitHubCredential(ctx, envToken, false); err != nil {
			return Credential{}, err
		}
		return a.credentialLocked(), nil
	}

	if err := a.refreshToken(ctx, false); err != nil {
		return Credential{}, err
	}
	return a.credentialLocked(), nil
}

func (a *Authenticator) useGitHubCredential(ctx context.Context, accessToken string, persistLegacyToken bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	accessToken = strings.TrimSpace(accessToken)
	if accessToken == "" {
		return ErrNotAuthenticated
	}
	if isSupportedCopilotBearer(accessToken) {
		a.copilotToken = accessToken
		a.copilotSourceFingerprint = sha256.Sum256([]byte(accessToken))
		a.tokenExpiry = time.Now().Add(directBearerTTL)
		return nil
	}

	return a.exchangeLegacyCopilotToken(ctx, accessToken, persistLegacyToken)
}

func isSupportedCopilotBearer(token string) bool {
	for _, prefix := range supportedCopilotBearerPrefixes {
		if strings.HasPrefix(token, prefix) {
			return true
		}
	}
	return false
}

func (a *Authenticator) refreshToken(ctx context.Context, allowDeviceFlow bool) error {
	if envToken, _ := lookupAccessTokenFromEnv(); envToken != "" {
		a.accessToken = envToken
		return a.useGitHubCredential(ctx, envToken, false)
	}

	currentAccessToken := a.accessToken
	var refreshErr error

	if currentAccessToken != "" {
		if err := a.useGitHubCredential(ctx, currentAccessToken, true); err == nil {
			return nil
		} else {
			refreshErr = err
		}
	}

	if err := a.loadAccessToken(); err == nil {
		if a.accessToken != currentAccessToken || currentAccessToken == "" {
			if err := a.useGitHubCredential(ctx, a.accessToken, true); err == nil {
				return nil
			} else {
				refreshErr = err
			}
		}
	} else if refreshErr == nil && !os.IsNotExist(err) {
		refreshErr = fmt.Errorf("loading access token: %w", err)
	}

	if refreshErr == nil || IsInteractiveLoginRequired(refreshErr) {
		if !a.hasSignedOutMarker() && a.isGitHubCLIAutoSignInEnabled() {
			if err := a.useGitHubCLICopilotToken(ctx); err == nil {
				return nil
			} else if !errors.Is(err, ErrNotAuthenticated) || refreshErr == nil {
				refreshErr = err
			}
		}
	}

	if refreshErr == nil {
		refreshErr = ErrNotAuthenticated
	}
	if !allowDeviceFlow {
		return refreshErr
	}
	if IsInteractiveLoginRequired(refreshErr) {
		return a.deviceCodeFlow(ctx)
	}
	return refreshErr
}

func (a *Authenticator) acquireDeviceFlow(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	a.deviceFlowOnce.Do(func() {
		a.deviceFlowGate = make(chan struct{}, 1)
	})
	select {
	case a.deviceFlowGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *Authenticator) releaseDeviceFlow() {
	<-a.deviceFlowGate
}

func (a *Authenticator) RequestDeviceCode(ctx context.Context) (*DeviceCodeResponse, error) {
	data := url.Values{
		"client_id": {githubClientID},
		"scope":     {"read:user"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deviceCodeURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("creating device code request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := a.do(req)
	if err != nil {
		return nil, fmt.Errorf("requesting device code: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var dcResp DeviceCodeResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAuthResponseBytes)).Decode(&dcResp); err != nil {
		return nil, fmt.Errorf("decoding device code response (HTTP %d): %w", resp.StatusCode, err)
	}
	if dcResp.Error != "" {
		return nil, fmt.Errorf("device code request failed: %s - %s", dcResp.Error, dcResp.ErrorDescription)
	}
	if dcResp.DeviceCode == "" || dcResp.UserCode == "" || dcResp.VerificationURI == "" {
		return nil, fmt.Errorf("device code request failed: HTTP %d response has no device code", resp.StatusCode)
	}
	return &dcResp, nil
}

func (a *Authenticator) PollForAuthorization(ctx context.Context, dcResp *DeviceCodeResponse) error {
	if a.signingOut.Load() {
		return ErrNotAuthenticated
	}
	if err := a.acquireDeviceFlow(ctx); err != nil {
		return err
	}
	defer a.releaseDeviceFlow()
	if a.signingOut.Load() {
		return ErrNotAuthenticated
	}
	return a.pollForAuthorization(ctx, dcResp)
}

func (a *Authenticator) pollForAuthorization(ctx context.Context, dcResp *DeviceCodeResponse) error {
	interval := time.Duration(dcResp.Interval) * time.Second
	if interval == 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(dcResp.ExpiresIn) * time.Second)

	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}

		tokenData := url.Values{
			"client_id":   {githubClientID},
			"device_code": {dcResp.DeviceCode},
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		}
		tokenReq, err := http.NewRequestWithContext(ctx, http.MethodPost, accessTokenURL, strings.NewReader(tokenData.Encode()))
		if err != nil {
			return fmt.Errorf("creating access token request: %w", err)
		}
		tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		tokenReq.Header.Set("Accept", "application/json")

		tokenResp, err := a.do(tokenReq)
		if err != nil {
			return fmt.Errorf("requesting access token: %w", err)
		}

		var atResp AccessTokenResponse
		decodeErr := json.NewDecoder(io.LimitReader(tokenResp.Body, maxAuthResponseBytes)).Decode(&atResp)
		_ = tokenResp.Body.Close()
		if decodeErr != nil {
			return fmt.Errorf("decoding access token response (HTTP %d): %w", tokenResp.StatusCode, decodeErr)
		}

		switch atResp.Error {
		case "":
			if strings.TrimSpace(atResp.AccessToken) == "" {
				return fmt.Errorf("access token request failed: HTTP %d response has no access token", tokenResp.StatusCode)
			}
			return a.completeDeviceAuthorization(ctx, atResp.AccessToken)
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
			continue
		default:
			return fmt.Errorf("oauth error: %s - %s", atResp.Error, atResp.ErrorDescription)
		}
	}

	return fmt.Errorf("device code flow timed out")
}

func (a *Authenticator) completeDeviceAuthorization(ctx context.Context, accessToken string) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if a.signingOut.Load() {
		return ErrNotAuthenticated
	}
	a.accessToken = accessToken
	if err := a.saveAccessToken(); err != nil {
		return fmt.Errorf("saving access token: %w", err)
	}
	if err := a.useGitHubCredential(ctx, accessToken, true); err != nil {
		return err
	}
	if isSupportedCopilotBearer(accessToken) {
		if err := os.Remove(filepath.Join(a.tokenDir, "api-key.json")); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing stale Copilot token cache: %w", err)
		}
	}
	if err := a.clearSignedOutMarker(); err != nil {
		return fmt.Errorf("clearing signed-out marker: %w", err)
	}
	if err := a.setGitHubCLIAutoSignIn(false); err != nil {
		return fmt.Errorf("saving auth preferences: %w", err)
	}
	return nil
}

func (a *Authenticator) deviceCodeFlow(ctx context.Context) error {
	dcResp, err := a.RequestDeviceCode(ctx)
	if err != nil {
		return err
	}

	if a.DeviceCodePrompt != nil {
		a.DeviceCodePrompt(dcResp.VerificationURI, dcResp.UserCode)
	} else {
		_, _ = fmt.Fprintf(os.Stderr, "Please visit %s and enter code: %s\n", dcResp.VerificationURI, dcResp.UserCode)
	}

	return a.pollForAuthorization(ctx, dcResp)
}

func (a *Authenticator) SignOut() error {
	a.signOutMu.Lock()
	defer a.signOutMu.Unlock()

	a.signingOut.Store(true)
	a.cancelSharedAuthCalls()

	if err := a.acquireDeviceFlow(context.Background()); err != nil {
		a.signingOut.Store(false)
		return err
	}

	a.mu.Lock()
	a.accessToken = ""
	a.copilotToken = ""
	a.copilotSourceFingerprint = [32]byte{}
	a.tokenExpiry = time.Time{}

	var errs []error
	for _, name := range []string{"access-token", "api-key.json"} {
		if err := os.Remove(filepath.Join(a.tokenDir, name)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("remove %s: %w", name, err))
		}
	}
	if err := a.setGitHubCLIAutoSignIn(false); err != nil {
		errs = append(errs, fmt.Errorf("writing auth preferences: %w", err))
	}
	if err := a.markSignedOut(); err != nil {
		errs = append(errs, fmt.Errorf("writing signed-out marker: %w", err))
	}

	a.generation.Add(1)
	a.abandonSharedAuthCalls()
	a.mu.Unlock()
	a.releaseDeviceFlow()
	a.signingOut.Store(false)

	if len(errs) > 0 {
		return fmt.Errorf("sign out cleanup: %w", errors.Join(errs...))
	}
	return nil
}

func (a *Authenticator) SignInWithGitHubCLI(ctx context.Context) error {
	if err := a.acquireDeviceFlow(ctx); err != nil {
		return err
	}
	defer a.releaseDeviceFlow()

	a.mu.Lock()
	defer a.mu.Unlock()

	previousAccessToken := a.accessToken
	previousCopilotToken := a.copilotToken
	previousSourceFingerprint := a.copilotSourceFingerprint
	previousTokenExpiry := a.tokenExpiry

	if err := a.useGitHubCLICopilotToken(ctx); err != nil {
		a.accessToken = previousAccessToken
		a.copilotToken = previousCopilotToken
		a.copilotSourceFingerprint = previousSourceFingerprint
		a.tokenExpiry = previousTokenExpiry
		return err
	}
	for _, name := range []string{"access-token", "api-key.json"} {
		if err := os.Remove(filepath.Join(a.tokenDir, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing stale %s: %w", name, err)
		}
	}
	if err := a.clearSignedOutMarker(); err != nil {
		return fmt.Errorf("clearing signed-out marker: %w", err)
	}
	if err := a.setGitHubCLIAutoSignIn(true); err != nil {
		return fmt.Errorf("saving auth preferences: %w", err)
	}

	return nil
}

func (a *Authenticator) getCopilotTokenURL() string {
	if a.copilotBaseURL != "" {
		return a.copilotBaseURL + "/copilot_internal/v2/token"
	}
	return copilotTokenURL
}

func (a *Authenticator) useGitHubCLICopilotToken(ctx context.Context) error {
	accessToken, err := a.gitHubCLIAccessToken(ctx)
	if err != nil {
		return err
	}

	if err := a.useGitHubCredential(ctx, accessToken, false); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	a.accessToken = ""
	return nil
}

func (a *Authenticator) exchangeLegacyCopilotToken(ctx context.Context, accessToken string, persist bool) error {
	ctResp, err := a.requestLegacyCopilotToken(ctx, accessToken)
	if err != nil {
		return err
	}

	a.copilotToken = ctResp.Token
	a.copilotSourceFingerprint = sha256.Sum256([]byte(accessToken))
	a.tokenExpiry = time.Unix(ctResp.ExpiresAt-300, 0)

	if persist {
		if err := a.saveCopilotToken(); err != nil {
			return fmt.Errorf("saving copilot token: %w", err)
		}
	}
	return nil
}

func (a *Authenticator) requestLegacyCopilotToken(ctx context.Context, accessToken string) (CopilotTokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.getCopilotTokenURL(), nil)
	if err != nil {
		return CopilotTokenResponse{}, fmt.Errorf("creating copilot token request: %w", err)
	}
	req.Header.Set("Authorization", "token "+accessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "GitHubCopilotChat/0.26.7")

	resp, err := a.do(req)
	if err != nil {
		return CopilotTokenResponse{}, fmt.Errorf("requesting copilot token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var ctResp CopilotTokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAuthResponseBytes)).Decode(&ctResp); err != nil {
		if resp.StatusCode == http.StatusUnauthorized {
			return CopilotTokenResponse{}, ErrInvalidAccessToken
		}
		return CopilotTokenResponse{}, fmt.Errorf("decoding copilot token response (HTTP %d): %w", resp.StatusCode, err)
	}

	if ctResp.Token == "" {
		if resp.StatusCode == http.StatusUnauthorized || isInvalidAccessTokenDetail(ctResp.ErrorDetails) {
			if strings.TrimSpace(ctResp.ErrorDetails) == "" {
				return CopilotTokenResponse{}, ErrInvalidAccessToken
			}
			return CopilotTokenResponse{}, fmt.Errorf("%w: %s", ErrInvalidAccessToken, ctResp.ErrorDetails)
		}
		if resp.StatusCode != http.StatusOK {
			if strings.TrimSpace(ctResp.ErrorDetails) != "" {
				return CopilotTokenResponse{}, fmt.Errorf("copilot token request failed with status %d: %s", resp.StatusCode, ctResp.ErrorDetails)
			}
			return CopilotTokenResponse{}, fmt.Errorf("copilot token request failed with status %d", resp.StatusCode)
		}
		if strings.TrimSpace(ctResp.ErrorDetails) == "" {
			return CopilotTokenResponse{}, fmt.Errorf("empty copilot token")
		}
		return CopilotTokenResponse{}, fmt.Errorf("empty copilot token: %s", ctResp.ErrorDetails)
	}

	if err := ctx.Err(); err != nil {
		return CopilotTokenResponse{}, err
	}
	return ctResp, nil
}

func newAuthHTTPClient(timeout time.Duration, useProxy bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if !useProxy {
		transport.Proxy = nil
	}

	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
}

func (a *Authenticator) do(req *http.Request) (*http.Response, error) {
	client := a.client
	if client == nil {
		client = newAuthHTTPClient(30*time.Second, true)
	}

	resp, err := client.Do(req)
	if err == nil || !shouldRetryWithoutProxy(req, err) {
		return resp, err
	}

	retryReq, retryErr := cloneRequest(req)
	if retryErr != nil {
		return nil, err
	}

	directClient := a.directClient
	if directClient == nil {
		timeout := client.Timeout
		if timeout == 0 {
			timeout = 30 * time.Second
		}
		directClient = newAuthHTTPClient(timeout, false)
	}

	resp, retryErr = directClient.Do(retryReq)
	if retryErr == nil {
		return resp, nil
	}

	return nil, fmt.Errorf("%w; direct retry without loopback proxy also failed: %w", err, retryErr)
}

func cloneRequest(req *http.Request) (*http.Request, error) {
	cloned := req.Clone(req.Context())
	if req.Body == nil || req.Body == http.NoBody {
		return cloned, nil
	}
	if req.GetBody == nil {
		return nil, errors.New("request body cannot be retried")
	}

	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	cloned.Body = body
	cloned.GetBody = req.GetBody
	return cloned, nil
}

func shouldRetryWithoutProxy(req *http.Request, err error) bool {
	if req == nil || req.URL == nil || err == nil {
		return false
	}

	proxyURL := proxyURLFromEnvironment(req.URL.Scheme)
	if proxyURL == nil || !isLoopbackProxyHost(proxyURL.Hostname()) {
		return false
	}

	errText := strings.ToLower(err.Error())
	return strings.Contains(errText, "proxyconnect tcp:") && strings.Contains(errText, "connection refused")
}

func proxyURLFromEnvironment(scheme string) *url.URL {
	for _, raw := range proxyEnvCandidates(scheme) {
		if strings.TrimSpace(raw) == "" {
			continue
		}

		proxyURL, err := url.Parse(raw)
		if err == nil && proxyURL.Host != "" {
			return proxyURL
		}

		if strings.Contains(raw, "://") {
			continue
		}

		proxyURL, err = url.Parse("http://" + raw)
		if err == nil && proxyURL.Host != "" {
			return proxyURL
		}
	}

	return nil
}

func proxyEnvCandidates(scheme string) []string {
	if strings.EqualFold(scheme, "https") {
		return []string{
			os.Getenv("HTTPS_PROXY"),
			os.Getenv("https_proxy"),
			os.Getenv("HTTP_PROXY"),
			os.Getenv("http_proxy"),
			os.Getenv("ALL_PROXY"),
			os.Getenv("all_proxy"),
		}
	}

	return []string{
		os.Getenv("HTTP_PROXY"),
		os.Getenv("http_proxy"),
		os.Getenv("ALL_PROXY"),
		os.Getenv("all_proxy"),
	}
}

func isLoopbackProxyHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (a *Authenticator) loadAccessToken() error {
	data, err := os.ReadFile(filepath.Join(a.tokenDir, "access-token"))
	if err != nil {
		return err
	}
	a.accessToken = strings.TrimSpace(string(data))
	if a.accessToken == "" {
		return ErrNotAuthenticated
	}
	return nil
}

func (a *Authenticator) signedOutMarkerPath() string {
	return filepath.Join(a.tokenDir, signedOutMarkerFile)
}

func (a *Authenticator) authPreferencesPath() string {
	return filepath.Join(a.tokenDir, authPreferencesFile)
}

func (a *Authenticator) loadAuthPreferences() (AuthPreferences, error) {
	data, err := os.ReadFile(a.authPreferencesPath())
	if err != nil {
		if os.IsNotExist(err) {
			return AuthPreferences{}, nil
		}
		return AuthPreferences{}, err
	}

	var prefs AuthPreferences
	if err := json.Unmarshal(data, &prefs); err != nil {
		return AuthPreferences{}, err
	}
	return prefs, nil
}

func (a *Authenticator) saveAuthPreferences(prefs AuthPreferences) error {
	data, err := json.MarshalIndent(prefs, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicWriteFile(a.authPreferencesPath(), data, 0o600)
}

func (a *Authenticator) isGitHubCLIAutoSignInEnabled() bool {
	prefs, err := a.loadAuthPreferences()
	if err != nil {
		return false
	}
	return prefs.GitHubCLIAutoSignIn
}

func (a *Authenticator) setGitHubCLIAutoSignIn(enabled bool) error {
	prefs, err := a.loadAuthPreferences()
	if err != nil {
		prefs = AuthPreferences{}
	}
	prefs.GitHubCLIAutoSignIn = enabled
	return a.saveAuthPreferences(prefs)
}

func (a *Authenticator) GitHubCLIAutoSignInEnabled() bool {
	return a.isGitHubCLIAutoSignInEnabled()
}

func (a *Authenticator) hasSignedOutMarker() bool {
	_, err := os.Stat(a.signedOutMarkerPath())
	return err == nil || !os.IsNotExist(err)
}

func (a *Authenticator) markSignedOut() error {
	return atomicWriteFile(a.signedOutMarkerPath(), []byte("signed out\n"), 0o600)
}

func (a *Authenticator) clearSignedOutMarker() error {
	if err := os.Remove(a.signedOutMarkerPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (a *Authenticator) gitHubCLIAccessToken(ctx context.Context) (string, error) {
	ghPath, err := a.gitHubCLIExecutable()
	if err != nil {
		return "", err
	}

	cmdCtx, cancel := context.WithTimeout(ctx, githubCLITokenTimeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, ghPath, "auth", "token", "--hostname", "github.com")
	cmd.Env = githubCLIEnvironment()

	output, err := cmd.Output()
	if err != nil {
		if cmdCtx.Err() != nil {
			return "", cmdCtx.Err()
		}
		return "", fmt.Errorf("%w: github cli auth token unavailable", ErrNotAuthenticated)
	}

	token := strings.TrimSpace(string(output))
	if token == "" {
		return "", fmt.Errorf("%w: github cli returned an empty token", ErrNotAuthenticated)
	}
	return token, nil
}

func (a *Authenticator) gitHubCLIExecutable() (string, error) {
	if strings.TrimSpace(a.githubCLIPath) != "" {
		return a.githubCLIPath, nil
	}

	if path, err := exec.LookPath("gh"); err == nil {
		return path, nil
	}

	for _, path := range githubCLICommonPaths {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode()&0o111 != 0 {
			return path, nil
		}
	}

	return "", fmt.Errorf("%w: gh executable not found", ErrNotAuthenticated)
}

func githubCLIEnvironment() []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env)+1)

	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_PROMPT_DISABLED":
			continue
		default:
			filtered = append(filtered, kv)
		}
	}

	filtered = append(filtered, "GH_PROMPT_DISABLED=1")
	return filtered
}

func (a *Authenticator) saveAccessToken() error {
	return atomicWriteFile(filepath.Join(a.tokenDir, "access-token"), []byte(a.accessToken), 0o600)
}

func (a *Authenticator) loadCopilotToken() error {
	data, err := os.ReadFile(filepath.Join(a.tokenDir, "api-key.json"))
	if err != nil {
		return err
	}
	var ctResp copilotTokenCache
	if err := json.Unmarshal(data, &ctResp); err != nil {
		return err
	}
	if ctResp.Token == "" {
		return errors.New("cached copilot token is empty")
	}
	if time.Now().Unix() >= ctResp.ExpiresAt-300 {
		return fmt.Errorf("copilot token expired")
	}
	var fingerprint [32]byte
	if ctResp.SourceFingerprint != "" {
		decoded, err := hex.DecodeString(ctResp.SourceFingerprint)
		if err != nil || len(decoded) != len(fingerprint) {
			return fmt.Errorf("invalid cached source credential fingerprint")
		}
		copy(fingerprint[:], decoded)
		if fingerprint == ([32]byte{}) {
			return fmt.Errorf("invalid cached source credential fingerprint")
		}
	}
	a.copilotToken = ctResp.Token
	a.copilotSourceFingerprint = fingerprint
	a.tokenExpiry = time.Unix(ctResp.ExpiresAt-300, 0)
	return nil
}

func (a *Authenticator) saveCopilotToken() error {
	cache := copilotTokenCache{CopilotTokenResponse: CopilotTokenResponse{
		Token: a.copilotToken, ExpiresAt: a.tokenExpiry.Add(300 * time.Second).Unix(),
	}}
	if a.copilotSourceFingerprint != ([32]byte{}) {
		cache.SourceFingerprint = hex.EncodeToString(a.copilotSourceFingerprint[:])
	}
	data, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(a.tokenDir, "api-key.json"), data, 0o600)
}

func lookupAccessTokenFromEnv() (string, string) {
	for _, name := range accessTokenEnvVars {
		if token := strings.TrimSpace(os.Getenv(name)); token != "" {
			return token, name
		}
	}
	return "", ""
}

func isInvalidAccessTokenDetail(detail string) bool {
	normalized := strings.ToLower(strings.TrimSpace(detail))
	return strings.Contains(normalized, "invalid access token")
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := tmp.Name()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("writing temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("setting temp file permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("closing temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("renaming temp file: %w", err)
	}
	return nil
}
