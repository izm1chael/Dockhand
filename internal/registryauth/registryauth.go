// Package registryauth parses per-registry container registry credentials
// from environment-style maps and provides redaction and Docker auth-header
// helpers. It has no dependencies outside the standard library.
//
// # Environment format
//
// Per-registry credentials are read from variables of the form
//
//	DOCKHAND_REGISTRY_AUTH_<HOST>=<username>:<password>
//
// where <HOST> is the registry host written in upper case with every '.'
// replaced by '_', for example:
//
//	DOCKHAND_REGISTRY_AUTH_DOCKER_IO=alice:s3cret
//	DOCKHAND_REGISTRY_AUTH_GHCR_IO=bob:ghp_token
//
// Because '_' is ambiguous when decoding (it may stand for '.' or '-'),
// matching is defined deterministically:
//
//  1. A registry host is normalized by lower-casing it, removing any URL
//     scheme, user info, path, query or fragment, dropping a trailing dot and
//     keeping the port.
//  2. Each variable is decoded by lower-casing the suffix and replacing '_'
//     with '.'; that decoded host is the key in Credentials. When several
//     variables decode to the same host, the lexicographically greatest
//     variable name wins.
//  3. Lookup tries the requested host first and then, for Docker Hub names,
//     the remaining aliases in the order docker.io, index.docker.io,
//     registry-1.docker.io. For each candidate an exact key match is tried
//     before an "encoded" match.
//  4. The encoded match re-encodes each Credentials key the same way as a
//     variable suffix (upper case, with '.', '-' and ':' replaced by '_') and
//     compares it with the encoded candidate. The lexicographically smallest
//     matching key wins. This recovers hosts containing '-' (such as
//     registry-1.docker.io) from variables that can only express '_'.
//
// The legacy global DOCKHAND_REGISTRY_USER and DOCKHAND_REGISTRY_PASS
// variables are used as a fallback when no per-registry entry matches; see
// Parse and ParseWithLegacy.
package registryauth

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const (
	// EnvPrefix prefixes per-registry credential variables, for example
	// DOCKHAND_REGISTRY_AUTH_DOCKER_IO.
	EnvPrefix = "DOCKHAND_REGISTRY_AUTH_"
)

// redacted is the fixed marker that replaces secrets in formatted output.
const redacted = "xxxxx"

// Credential is a username and password (or access token) for one registry.
type Credential struct {
	// Username is the registry account name. It may be empty when the
	// registry only needs a token.
	Username string
	// Password is the registry password or access token. It is never
	// printed by String or GoString.
	Password string
}

// String implements fmt.Stringer. It returns the username followed by a
// fixed redaction marker, for example "alice:xxxxx", and never includes the
// password. A zero Credential returns the empty string.
func (c Credential) String() string {
	if c.Username == "" && c.Password == "" {
		return ""
	}
	if c.Username == "" {
		return redacted
	}
	return c.Username + ":" + redacted
}

// GoString implements fmt.GoStringer so that %#v output is redacted too.
func (c Credential) GoString() string {
	return fmt.Sprintf("registryauth.Credential{Username: %q, Password: %q}", c.Username, redacted)
}

// isZero reports whether c holds no credentials at all.
func (c Credential) isZero() bool {
	return c.Username == "" && c.Password == ""
}

// Config is a set of registry credentials. Lookup consults Credentials first
// and falls back to Legacy.
type Config struct {
	// Credentials maps normalized registry hosts to their credentials, as
	// produced by Parse or ParseWithLegacy.
	Credentials map[string]Credential
	// Legacy is the global credential used when no per-registry entry
	// matches. Its zero value means there is no fallback.
	Legacy Credential
}

// Parse builds a Config from an environment-style map. Per-registry
// credentials are read from DOCKHAND_REGISTRY_AUTH_<HOST> entries (see the
// package documentation). Use ParseWithLegacy when a global fallback is also
// configured; this package deliberately does not know the daemon's legacy
// environment variable names.
func Parse(env map[string]string) Config {
	return ParseWithLegacy(env, "", "")
}

// ParseWithLegacy is like Parse, but the legacy global credential is taken
// from legacyUser and legacyPass instead of the environment. Per-registry
// entries always win over the legacy fallback.
func ParseWithLegacy(env map[string]string, legacyUser, legacyPass string) Config {
	cfg := Config{
		Credentials: make(map[string]Credential),
		Legacy:      Credential{Username: legacyUser, Password: legacyPass},
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		if strings.HasPrefix(k, EnvPrefix) {
			keys = append(keys, k)
		}
	}
	// Sorted processing makes duplicate decodes deterministic: the
	// lexicographically greatest variable name is applied last and wins.
	sort.Strings(keys)
	for _, k := range keys {
		suffix := strings.TrimPrefix(k, EnvPrefix)
		value := env[k]
		if suffix == "" || value == "" {
			continue
		}
		cred := parseCredential(value)
		if cred.isZero() {
			continue
		}
		cfg.Credentials[decodeHost(suffix)] = cred
	}
	return cfg
}

// Lookup returns the credential for host. The host is normalized (lower-case,
// without scheme, user info, path, query or fragment) and matched against
// Credentials as described in the package documentation; Docker Hub aliases
// (docker.io, index.docker.io and registry-1.docker.io) are treated as the
// same registry. When nothing matches, the Legacy credential is returned if
// it is non-zero.
func (c Config) Lookup(host string) (Credential, bool) {
	h := normalizeHost(host)
	candidates := make([]string, 0, len(dockerHubHosts))
	candidates = append(candidates, h)
	if isDockerHub(h) {
		for _, alias := range dockerHubHosts {
			if alias != h {
				candidates = append(candidates, alias)
			}
		}
	}
	for _, candidate := range candidates {
		if cred, ok := c.Credentials[candidate]; ok {
			return cred, true
		}
		if cred, ok := c.encodedMatch(candidate); ok {
			return cred, true
		}
	}
	if !c.Legacy.isZero() {
		return c.Legacy, true
	}
	return Credential{}, false
}

// encodedMatch finds a Credentials entry whose encoded form equals the
// encoded form of host. Keys are visited in sorted order so the result is
// deterministic when several keys encode identically.
func (c Config) encodedMatch(host string) (Credential, bool) {
	want := encodeHost(host)
	keys := make([]string, 0, len(c.Credentials))
	for k := range c.Credentials {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if encodeHost(normalizeHost(k)) == want {
			return c.Credentials[k], true
		}
	}
	return Credential{}, false
}

// AuthHeader returns the base64-encoded JSON credential blob understood by
// the Docker daemon, for example for the X-Registry-Auth header. The encoded
// JSON object has the shape {"username":"...","password":"..."} and uses
// standard base64, matching what Dockhand's daemon has always sent. It
// returns the empty string for a zero Credential.
func AuthHeader(c Credential) string {
	if c.isZero() {
		return ""
	}
	payload := []byte(
		`{"username":` + marshalString(c.Username) + `,"password":` + marshalString(c.Password) + `}`,
	)
	return base64.StdEncoding.EncodeToString(payload)
}

// marshalString JSON-encodes a single string, escaping it correctly. The auth
// payload is assembled field by field so no marshaled struct carries a
// password field.
func marshalString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		// Strings always marshal successfully.
		return `""`
	}
	return string(b)
}

var (
	// userInfoRe matches the password in URL user info.
	userInfoRe = regexp.MustCompile(`(://[^/@\s:]+:)[^@\s]+@`)
	// secretKVRe matches key/value pairs whose key names a secret. The key
	// may be surrounded by quotes and the prefix group keeps whatever
	// boundary character (space, '_', '-', quote, ...) preceded it.
	secretKVRe = regexp.MustCompile(`(?i)(^|[^a-z0-9])(password|passwd|pass|secret|token|authorization|auth|api[_-]?key|apikey)(\s*["']?\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;&]+)`)
	// authSchemeRe matches Basic and Bearer authentication tokens.
	authSchemeRe = regexp.MustCompile(`(?i)\b(basic|bearer)\s+[A-Za-z0-9._~+/=-]{8,}`)
)

// Redact masks credentials in s so it is safe to log. It replaces passwords
// in URL user info, values of password, token, secret, authorization, auth and
// API-key style key/value pairs (including JSON), and Basic/Bearer
// authentication tokens with a fixed marker. It is best-effort: it cannot
// recognize a secret that appears with no such context.
func Redact(s string) string {
	s = authSchemeRe.ReplaceAllStringFunc(s, func(m string) string {
		fields := strings.Fields(m)
		return fields[0] + " " + redacted
	})
	s = userInfoRe.ReplaceAllString(s, "${1}"+redacted+"@")
	return secretKVRe.ReplaceAllStringFunc(s, redactKeyValue)
}

// redactKeyValue redacts the value of a single key/value match, preserving
// surrounding quotes.
func redactKeyValue(m string) string {
	parts := secretKVRe.FindStringSubmatch(m)
	if parts == nil {
		return m
	}
	prefix, key, sep, value := parts[1], parts[2], parts[3], parts[4]
	switch {
	case len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"':
		return prefix + key + sep + `"` + redacted + `"`
	case len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'':
		return prefix + key + sep + `'` + redacted + `'`
	default:
		return prefix + key + sep + redacted
	}
}

// parseCredential splits a user:password value at the first colon. A value
// without a colon is treated as a token, that is, as the password with an
// empty username.
func parseCredential(value string) Credential {
	if user, pass, ok := strings.Cut(value, ":"); ok {
		return Credential{Username: user, Password: pass}
	}
	return Credential{Password: value}
}

// hostEncoder maps host separators that cannot portably appear in an
// environment variable name to '_'.
var hostEncoder = strings.NewReplacer(".", "_", "-", "_", ":", "_")

// encodeHost encodes host the way an environment variable suffix is written:
// upper case with '.', '-' and ':' replaced by '_'.
func encodeHost(host string) string {
	return hostEncoder.Replace(strings.ToUpper(host))
}

// decodeHost decodes an environment variable suffix. '_' is decoded as '.',
// which is the documented canonical interpretation; Lookup's encoded match
// recovers the '-' case.
func decodeHost(suffix string) string {
	return strings.ReplaceAll(strings.ToLower(suffix), "_", ".")
}

// normalizeHost reduces a registry host to lower-case host[:port] without
// scheme, user info, path, query, fragment or trailing dot.
func normalizeHost(host string) string {
	h := strings.TrimSpace(strings.ToLower(host))
	if i := strings.Index(h, "://"); i >= 0 {
		h = h[i+len("://"):]
	}
	if i := strings.LastIndex(h, "@"); i >= 0 {
		h = h[i+1:]
	}
	if i := strings.IndexAny(h, "/?#"); i >= 0 {
		h = h[:i]
	}
	return strings.TrimSuffix(h, ".")
}

// dockerHubHosts lists the host names that all refer to Docker Hub, in the
// order aliases are tried after the requested host.
var dockerHubHosts = []string{"docker.io", "index.docker.io", "registry-1.docker.io"}

// isDockerHub reports whether host is one of the Docker Hub names.
func isDockerHub(host string) bool {
	for _, h := range dockerHubHosts {
		if h == host {
			return true
		}
	}
	return false
}
