// Package grantauth authenticates an operator who may grant extra budget
// to one issue. The daemon stores SHA-256 hashes of the tokens, never the
// tokens, and compares a presented bearer in constant time.
package grantauth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/sortie-ai/sortie/internal/storage"
)

// Environment variables that configure grants. Unset, the mutating routes
// are disabled and the bounds are [storage.DefaultGrantBounds].
const (
	EnvTokens            = "SORTIE_ADMIN_GRANT_TOKENS" //nolint:gosec // G101: an environment variable name, not a credential
	EnvMaxSessions       = "SORTIE_ADMIN_GRANT_MAX_SESSIONS"
	EnvMaxSessionsActive = "SORTIE_ADMIN_GRANT_MAX_SESSIONS_ACTIVE"
)

// AuthStatus is the result of checking a bearer against the configured hashes.
type AuthStatus int

const (
	AuthDisabled AuthStatus = iota // no hash is configured; grants are off
	AuthMissing                    // the request carried no bearer
	AuthRejected                   // the bearer matched no hash
	AuthOK                         // the bearer matched; ID is the key id
)

// Token is one configured admin key: an id the ledger records as
// granted_by, and the SHA-256 of the secret.
type Token struct {
	ID   string
	Hash [sha256.Size]byte
}

// Config is the daemon's grant authority. A zero Config disables the
// mutating routes.
type Config struct {
	Tokens []Token
	Bounds storage.GrantBounds
}

// Enabled reports whether at least one token hash is configured.
func (c Config) Enabled() bool {
	return len(c.Tokens) > 0
}

// KeyIDs returns the configured key ids, in order, for a startup log that
// must not include a hash.
func (c Config) KeyIDs() []string {
	ids := make([]string, len(c.Tokens))
	for i, token := range c.Tokens {
		ids[i] = token.ID
	}
	return ids
}

// Authenticate checks the Authorization header value. The comparison walks
// every configured hash and uses constant-time equality, so a mismatch
// does not reveal which key was tried.
func (c Config) Authenticate(authorization string) (id string, status AuthStatus) {
	if !c.Enabled() {
		return "", AuthDisabled
	}
	token, ok := bearerToken(authorization)
	if !ok {
		return "", AuthMissing
	}
	sum := sha256.Sum256([]byte(token))
	var matched string
	var found int
	for _, configured := range c.Tokens {
		eq := subtle.ConstantTimeCompare(sum[:], configured.Hash[:])
		if eq == 1 && found == 0 {
			matched = configured.ID
		}
		found |= eq
	}
	if found == 1 {
		return matched, AuthOK
	}
	return "", AuthRejected
}

func bearerToken(header string) (string, bool) {
	const scheme = "bearer "
	if len(header) < len(scheme) || !strings.EqualFold(header[:len(scheme)], scheme) {
		return "", false
	}
	token := strings.TrimSpace(header[len(scheme):])
	if token == "" || strings.Contains(token, " ") {
		return "", false
	}
	return token, true
}

// tokenFile is the JSON shape of one key, in the env value and in the file.
type tokenFile struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

// Load reads the token hashes and the bounds. filePath, when set, is the
// only token source; otherwise EnvTokens is read. An empty configuration
// is valid and disables the mutating routes. A hash or a bound that does
// not parse is an error.
func Load(getenv func(string) string, filePath string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	bounds, err := boundsFromEnv(getenv)
	if err != nil {
		return Config{}, err
	}
	raw, source, err := tokenSource(getenv, filePath)
	if err != nil {
		return Config{}, err
	}
	tokens, err := parseTokens(raw)
	if err != nil {
		return Config{}, fmt.Errorf("%s: %w", source, err)
	}
	return Config{Tokens: tokens, Bounds: bounds}, nil
}

func tokenSource(getenv func(string) string, filePath string) (raw, source string, err error) {
	if filePath != "" {
		body, err := os.ReadFile(filePath) //nolint:gosec // G304: the operator names this file with --admin-grant-tokens-file
		if err != nil {
			return "", "", fmt.Errorf("read admin grant tokens from %s: %w", filePath, err)
		}
		return string(body), "admin grant token file", nil
	}
	return getenv(EnvTokens), EnvTokens, nil
}

func parseTokens(raw string) ([]Token, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var rows []tokenFile
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return nil, fmt.Errorf("grant tokens must be a JSON array of {id, sha256}: %w", err)
	}
	tokens := make([]Token, 0, len(rows))
	seen := map[string]struct{}{}
	for i, row := range rows {
		id := strings.TrimSpace(row.ID)
		if id == "" {
			return nil, fmt.Errorf("grant token %d: id is empty", i)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("grant token id %q is repeated", id)
		}
		seen[id] = struct{}{}
		sum, err := parseSHA256(row.SHA256)
		if err != nil {
			return nil, fmt.Errorf("grant token %q: %w", id, err)
		}
		tokens = append(tokens, Token{ID: id, Hash: sum})
	}
	return tokens, nil
}

func parseSHA256(hexText string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	text := strings.TrimSpace(hexText)
	if len(text) != sha256.Size*2 {
		return sum, fmt.Errorf("sha256 must be %d hex characters", sha256.Size*2)
	}
	decoded, err := hex.DecodeString(text)
	if err != nil {
		return sum, fmt.Errorf("sha256 is not hex: %w", err)
	}
	copy(sum[:], decoded)
	return sum, nil
}

func boundsFromEnv(getenv func(string) string) (storage.GrantBounds, error) {
	bounds := storage.DefaultGrantBounds()
	var err error
	if bounds.MaxSessionsPerGrant, err = positiveInt(getenv, EnvMaxSessions, bounds.MaxSessionsPerGrant); err != nil {
		return storage.GrantBounds{}, err
	}
	if bounds.MaxSessionsActive, err = positiveInt(getenv, EnvMaxSessionsActive, bounds.MaxSessionsActive); err != nil {
		return storage.GrantBounds{}, err
	}
	if bounds.MaxSessionsPerGrant > bounds.MaxSessionsActive {
		return storage.GrantBounds{}, fmt.Errorf("%s (%d) is above %s (%d)", EnvMaxSessions, bounds.MaxSessionsPerGrant, EnvMaxSessionsActive, bounds.MaxSessionsActive)
	}
	return bounds, nil
}

func positiveInt(getenv func(string) string, key string, fallback int) (int, error) {
	raw := strings.TrimSpace(getenv(key))
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", key)
	}
	return n, nil
}
