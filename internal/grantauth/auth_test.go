package grantauth

import (
	"crypto/sha256"
	"testing"

	"github.com/sortie-ai/sortie/internal/storage"
)

func TestAuthenticate(t *testing.T) {
	t.Parallel()

	const secret = "correct-horse"
	sum := sha256.Sum256([]byte(secret))
	cfg := Config{Tokens: []Token{{ID: "alice", Hash: sum}}, Bounds: storage.DefaultGrantBounds()}

	if _, status := cfg.Authenticate(""); status != AuthMissing {
		t.Errorf("missing bearer = %v, want AuthMissing", status)
	}
	if _, status := cfg.Authenticate("Bearer wrong"); status != AuthRejected {
		t.Errorf("wrong bearer = %v, want AuthRejected", status)
	}
	id, status := cfg.Authenticate("Bearer " + secret)
	if status != AuthOK || id != "alice" {
		t.Errorf("right bearer = %q %v, want alice AuthOK", id, status)
	}
	if _, status := (Config{}).Authenticate("Bearer " + secret); status != AuthDisabled {
		t.Errorf("unconfigured = %v, want AuthDisabled", status)
	}
}

func TestLoadBounds(t *testing.T) {
	t.Parallel()

	cfg, err := Load(func(string) string { return "" }, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Enabled() {
		t.Fatal("Enabled() = true, want false when no hash is configured")
	}
	if cfg.Bounds != storage.DefaultGrantBounds() {
		t.Errorf("Bounds = %+v, want the defaults", cfg.Bounds)
	}

	_, err = Load(func(key string) string {
		if key == EnvMaxSessions {
			return "9"
		}
		if key == EnvMaxSessionsActive {
			return "6"
		}
		return ""
	}, "")
	if err == nil {
		t.Fatal("Load accepted a per-grant session bound above the active bound")
	}
}
