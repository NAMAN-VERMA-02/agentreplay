// Package redact replaces secrets with keyed fingerprints before anything is written.
//
// A fingerprint is HMAC-SHA256(key, value), so two requests that differ only in a
// secret still hash differently, but the secret itself never reaches the cassette.
package redact

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// KeyEnv names the environment variable that holds the HMAC key.
const KeyEnv = "AGENTREPLAY_HMAC_KEY"

// DefaultPatterns catch common credential formats in any string value.
//
// Only the short "sk-" also ends ordinary words ("risk-", "task-"), so it needs the start
// of a word. A key can follow a letter that belongs to an escape: "\n", "%3D", a terminal
// color. The other prefixes stay unanchored: a missed key is worse than a changed word.
var DefaultPatterns = []string{
	`(?:\b|[0-9_]|\\[nrt]|\\u[0-9A-Fa-f]{4}|%[0-9A-Fa-f]{2}|\x1b\[[0-9;]*m)sk-[A-Za-z0-9_\-]{16,}`, // OpenAI and Anthropic style keys
	`gh[pousr]_[A-Za-z0-9]{20,}`,         // GitHub tokens
	`github_pat_[A-Za-z0-9_]{20,}`,       // GitHub fine-grained tokens
	`xox[abprs]-[A-Za-z0-9\-]{10,}`,      // Slack tokens
	`AKIA[0-9A-Z]{16}`,                   // AWS access key ids
	`(?i)bearer\s+[A-Za-z0-9._\-]{16,}`,  // bearer tokens pasted into text
	`-----BEGIN [A-Z ]*PRIVATE KEY-----`, // PEM private key headers
}

// Rules are stored in the cassette header so replay applies exactly the same ones.
type Rules struct {
	// Patterns are regexes; every match inside any string or object key is replaced.
	Patterns []string `json:"patterns,omitempty" yaml:"patterns"`
	// Paths are dotted JSON paths ("*" matches any key or index); the whole value is replaced.
	Paths []string `json:"paths,omitempty" yaml:"paths"`
	// Ignore are dotted JSON paths dropped before hashing (volatile fields such as timestamps).
	Ignore []string `json:"ignore,omitempty" yaml:"ignore"`
}

// WithDefaults returns r plus the default patterns, without duplicates.
func (r Rules) WithDefaults() Rules {
	seen := map[string]bool{}
	var pats []string
	for _, p := range append(append([]string{}, DefaultPatterns...), r.Patterns...) {
		if !seen[p] {
			seen[p] = true
			pats = append(pats, p)
		}
	}
	r.Patterns = pats
	return r
}

// Seal returns r without the user's own patterns, and those patterns encrypted with
// the key. A user pattern can be the secret itself, so it must not be readable in a
// cassette; replay needs the same key anyway. sealed is empty if there are none.
func (r Rules) Seal(key []byte) (public Rules, sealed string, err error) {
	var own []string
	public = r
	public.Patterns = nil
	for _, p := range r.Patterns {
		if slices.Contains(DefaultPatterns, p) {
			public.Patterns = append(public.Patterns, p)
		} else {
			own = append(own, p)
		}
	}
	if own == nil {
		return public, "", nil
	}
	plain, err := json.Marshal(own)
	if err != nil {
		return Rules{}, "", err
	}
	aead, err := sealer(key)
	if err != nil {
		return Rules{}, "", err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	return public, hex.EncodeToString(aead.Seal(nonce, nonce, plain, nil)), nil
}

// Unseal is the reverse of Seal.
func (r Rules) Unseal(key []byte, sealed string) (Rules, error) {
	if sealed == "" {
		return r, nil
	}
	aead, err := sealer(key)
	if err != nil {
		return Rules{}, err
	}
	bad := errors.New("the redaction patterns in the cassette header cannot be decrypted")
	b, err := hex.DecodeString(sealed)
	if err != nil || len(b) < aead.NonceSize() {
		return Rules{}, bad
	}
	plain, err := aead.Open(nil, b[:aead.NonceSize()], b[aead.NonceSize():], nil)
	if err != nil {
		return Rules{}, bad
	}
	var own []string
	if json.Unmarshal(plain, &own) != nil {
		return Rules{}, bad
	}
	r.Patterns = append(slices.Clone(r.Patterns), own...)
	return r, nil
}

func sealer(key []byte) (cipher.AEAD, error) {
	h := hmac.New(sha256.New, key)
	h.Write([]byte("agentreplay-seal"))
	block, err := aes.NewCipher(h.Sum(nil))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Redactor applies Rules with a key.
type Redactor struct {
	key      []byte
	patterns []*regexp.Regexp
	paths    [][]string
}

// New compiles rules. An empty key is refused: there is no unkeyed fallback.
func New(key []byte, r Rules) (*Redactor, error) {
	if len(key) == 0 {
		return nil, errors.New("no HMAC key: set " + KeyEnv)
	}
	red := &Redactor{key: key}
	for _, p := range r.Patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("redaction pattern %q: %w", p, err)
		}
		red.patterns = append(red.patterns, re)
	}
	for _, p := range r.Paths {
		red.paths = append(red.paths, SplitPath(p))
	}
	return red, nil
}

// KeyCheck lets replay prove it holds the same key without storing the key.
func KeyCheck(key []byte) string { return mac(key, "agentreplay-keycheck") }

// Fingerprint is the replacement for one secret value.
func (r *Redactor) Fingerprint(s string) string { return "hmac:" + mac(r.key, s)[:32] }

func mac(key []byte, s string) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))
}

// Apply returns a redacted copy of a decoded JSON value.
func (r *Redactor) Apply(v any) any { return r.walk(v, nil, 0) }

// ApplyBody is Apply for the body of an LLM response. Requests are stored with their
// body under "body", so a path rule matches here with that prefix, and without it.
func (r *Redactor) ApplyBody(v any) any { return r.walk(v, []string{"body"}, 1) }

// fingerprintRe matches values that are already fingerprints. In replay the agent
// echoes fingerprints it received from replayed responses; redacting them again
// would change the hash and break matching.
var fingerprintRe = regexp.MustCompile(`^hmac:[0-9a-f]{32}$`)

// walk redacts v, which sits at path. Path rules may leave out the first prefix segments.
func (r *Redactor) walk(v any, path []string, prefix int) any {
	if s, ok := v.(string); ok && fingerprintRe.MatchString(s) {
		return s
	}
	if r.pathMatches(path) || prefix > 0 && r.pathMatches(path[prefix:]) {
		if s, ok := v.(string); ok {
			return r.Fingerprint(s)
		}
		b, _ := json.Marshal(v)
		return r.Fingerprint(string(b))
	}
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[r.text(k)] = r.walk(val, append(path, k), prefix)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = r.walk(val, append(path, strconv.Itoa(i)), prefix)
		}
		return out
	case string:
		return r.text(t)
	default:
		return v
	}
}

func (r *Redactor) text(s string) string {
	if fingerprintRe.MatchString(s) {
		return s
	}
	for _, re := range r.patterns {
		s = re.ReplaceAllStringFunc(s, r.Fingerprint)
	}
	return s
}

func (r *Redactor) pathMatches(path []string) bool {
	for _, p := range r.paths {
		if MatchPath(p, path) {
			return true
		}
	}
	return false
}

// SplitPath turns "a.b.*.c" into its segments.
func SplitPath(p string) []string { return strings.Split(p, ".") }

// MatchPath reports whether a concrete path matches a pattern with "*" segments.
func MatchPath(pattern, path []string) bool {
	if len(pattern) != len(path) || len(path) == 0 {
		return false
	}
	for i := range pattern {
		if pattern[i] != "*" && pattern[i] != path[i] {
			return false
		}
	}
	return true
}
