package auth

import (
	"crypto/sha256"
	"testing"
)

func TestCurrentSourceFingerprint(t *testing.T) {
	var missing *Authenticator
	if _, known := missing.CurrentSourceFingerprint(); known {
		t.Fatal("nil authenticator reported a current source")
	}
	a := NewTestAuthenticator("bearer")
	if got, known := a.CurrentSourceFingerprint(); !known || got != sha256.Sum256([]byte("bearer")) {
		t.Fatalf("CurrentSourceFingerprint() = %x, %v; want the bearer fingerprint", got, known)
	}
	a.copilotSourceFingerprint = sha256.Sum256([]byte("ghu_source"))
	if got, known := a.CurrentSourceFingerprint(); !known || got != a.copilotSourceFingerprint {
		t.Fatalf("CurrentSourceFingerprint() = %x, %v; want the source fingerprint", got, known)
	}
	a.mu.Lock()
	_, known := a.CurrentSourceFingerprint()
	a.mu.Unlock()
	if known {
		t.Fatal("CurrentSourceFingerprint() waited for or bypassed a held credential lock")
	}
}
