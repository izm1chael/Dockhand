package registryauth

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"UNRELATED":                         "value",
		"DOCKHAND_REGISTRY_AUTH_DOCKER_IO":  "alice:secret",
		"DOCKHAND_REGISTRY_AUTH_GHCR_IO":    "bob:token",
		"DOCKHAND_REGISTRY_AUTH_QUAY_IO":    "carol:",
		"DOCKHAND_REGISTRY_AUTH_EMPTY_IO":   "",
		"DOCKHAND_REGISTRY_AUTH_":           "nobody:nothing",
		"DOCKHAND_REGISTRY_AUTH_NOCOLON_ID": "justatoken",
	}
	cfg := Parse(env)
	if len(cfg.Credentials) != 4 {
		t.Fatalf("got %d credentials, want 4: %#v", len(cfg.Credentials), cfg.Credentials)
	}
	want := map[string]Credential{
		"docker.io":  {Username: "alice", Password: "secret"},
		"ghcr.io":    {Username: "bob", Password: "token"},
		"quay.io":    {Username: "carol"},
		"nocolon.id": {Password: "justatoken"},
	}
	for host, cred := range want {
		if got := cfg.Credentials[host]; got != cred {
			t.Errorf("Credentials[%q] = %#v, want %#v", host, got, cred)
		}
	}
	if cfg.Legacy != (Credential{}) {
		t.Errorf("Legacy = %#v, want zero", cfg.Legacy)
	}
}

func TestParseDuplicateDecodeLastSortedWins(t *testing.T) {
	t.Parallel()
	// Both variables decode to "docker.io". Sorted order puts
	// "..._DOCKER.IO" before "..._DOCKER_IO", so the latter wins.
	cfg := Parse(map[string]string{
		"DOCKHAND_REGISTRY_AUTH_DOCKER_IO": "underscore:u",
		"DOCKHAND_REGISTRY_AUTH_DOCKER.IO": "dot:d",
	})
	got, ok := cfg.Lookup("docker.io")
	if !ok {
		t.Fatal("Lookup(docker.io) = false, want true")
	}
	want := Credential{Username: "underscore", Password: "u"}
	if got != want {
		t.Errorf("Lookup(docker.io) = %#v, want %#v", got, want)
	}
}

func TestParseCredential(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value string
		want  Credential
	}{
		{value: "user:pass", want: Credential{Username: "user", Password: "pass"}},
		{value: "user:pa:ss", want: Credential{Username: "user", Password: "pa:ss"}},
		{value: "token", want: Credential{Password: "token"}},
		{value: ":pass", want: Credential{Password: "pass"}},
		{value: "user:", want: Credential{Username: "user"}},
		{value: "", want: Credential{}},
	}
	for _, tt := range tests {
		if got := parseCredential(tt.value); got != tt.want {
			t.Errorf("parseCredential(%q) = %#v, want %#v", tt.value, got, tt.want)
		}
	}
}

func TestParseHasNoLegacyFallback(t *testing.T) {
	t.Parallel()
	cfg := Parse(map[string]string{EnvPrefix + "DOCKER_IO": "alice:secret"})
	if cfg.Legacy != (Credential{}) {
		t.Fatalf("Parse must not invent a legacy credential, got %#v", cfg.Legacy)
	}
	got, ok := cfg.Lookup("docker.io")
	if !ok || got.Username != "alice" {
		t.Errorf("Lookup(docker.io) = %#v, %v; want per-registry credential", got, ok)
	}
}

func TestParseWithLegacyExplicit(t *testing.T) {
	t.Parallel()
	cfg := ParseWithLegacy(map[string]string{}, "explicit", "explicitpass")
	want := Credential{Username: "explicit", Password: "explicitpass"}
	if cfg.Legacy != want {
		t.Errorf("Legacy = %#v, want %#v", cfg.Legacy, want)
	}
}

func TestLookup(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		creds map[string]Credential
		host  string
		want  Credential
		found bool
	}{
		{
			name:  "exact host",
			creds: map[string]Credential{"ghcr.io": {Username: "bob", Password: "token"}},
			host:  "ghcr.io",
			want:  Credential{Username: "bob", Password: "token"},
			found: true,
		},
		{
			name:  "host is normalized",
			creds: map[string]Credential{"index.docker.io": {Username: "alice"}},
			host:  "https://index.docker.io/v1/",
			want:  Credential{Username: "alice"},
			found: true,
		},
		{
			name:  "upper case host",
			creds: map[string]Credential{"ghcr.io": {Username: "bob"}},
			host:  "GHCR.IO",
			want:  Credential{Username: "bob"},
			found: true,
		},
		{
			name:  "docker hub alias from docker.io",
			creds: map[string]Credential{"docker.io": {Username: "alice"}},
			host:  "registry-1.docker.io",
			want:  Credential{Username: "alice"},
			found: true,
		},
		{
			name:  "docker hub alias from index",
			creds: map[string]Credential{"index.docker.io": {Username: "alice"}},
			host:  "docker.io",
			want:  Credential{Username: "alice"},
			found: true,
		},
		{
			name: "specific encoded entry beats hub alias",
			creds: map[string]Credential{
				"docker.io":            {Username: "generic"},
				"registry.1.docker.io": {Username: "specific"},
			},
			host:  "registry-1.docker.io",
			want:  Credential{Username: "specific"},
			found: true,
		},
		{
			name:  "exact key beats encoded key",
			creds: map[string]Credential{"my-registry.example.com": {Username: "exact"}, "my.registry.example.com": {Username: "encoded"}},
			host:  "my-registry.example.com",
			want:  Credential{Username: "exact"},
			found: true,
		},
		{
			name:  "hyphen recovered through encoded match",
			creds: map[string]Credential{"my.registry.example.com": {Username: "encoded"}},
			host:  "my-registry.example.com",
			want:  Credential{Username: "encoded"},
			found: true,
		},
		{
			name:  "port recovered through encoded match",
			creds: map[string]Credential{"registry.example.com.5000": {Username: "withport"}},
			host:  "registry.example.com:5000",
			want:  Credential{Username: "withport"},
			found: true,
		},
		{
			name:  "unknown host",
			creds: map[string]Credential{"ghcr.io": {Username: "bob"}},
			host:  "quay.io",
			found: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{Credentials: tt.creds}
			got, ok := cfg.Lookup(tt.host)
			if ok != tt.found {
				t.Fatalf("Lookup(%q) found = %v, want %v", tt.host, ok, tt.found)
			}
			if got != tt.want {
				t.Errorf("Lookup(%q) = %#v, want %#v", tt.host, got, tt.want)
			}
		})
	}
}

func TestLookupLegacyFallback(t *testing.T) {
	t.Parallel()
	legacy := Credential{Username: "legacy", Password: "legacypass"}

	cfg := Config{
		Credentials: map[string]Credential{"ghcr.io": {Username: "bob"}},
		Legacy:      legacy,
	}
	if got, ok := cfg.Lookup("docker.io"); !ok || got != legacy {
		t.Errorf("Lookup(docker.io) = %#v, %v; want legacy %#v", got, ok, legacy)
	}
	if got, ok := cfg.Lookup("ghcr.io"); !ok || got.Username != "bob" {
		t.Errorf("Lookup(ghcr.io) = %#v, %v; want per-registry credential", got, ok)
	}

	noLegacy := Config{Credentials: map[string]Credential{}}
	if got, ok := noLegacy.Lookup("docker.io"); ok || got != (Credential{}) {
		t.Errorf("Lookup(docker.io) without legacy = %#v, %v; want zero, false", got, ok)
	}
}

func TestCredentialStringRedacts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		cred     Credential
		want     string
		contains string
	}{
		{name: "user and password", cred: Credential{Username: "alice", Password: "hunter2"}, want: "alice:xxxxx", contains: "alice"},
		{name: "password only", cred: Credential{Password: "hunter2"}, want: "xxxxx"},
		{name: "user only", cred: Credential{Username: "alice"}, want: "alice:xxxxx", contains: "alice"},
		{name: "zero", cred: Credential{}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tt.cred.String()
			if got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
			if strings.Contains(got, "hunter2") {
				t.Errorf("String() leaked the password: %q", got)
			}
			if tt.contains != "" && !strings.Contains(got, tt.contains) {
				t.Errorf("String() = %q, want it to contain %q", got, tt.contains)
			}
		})
	}
}

func TestCredentialGoStringRedacts(t *testing.T) {
	t.Parallel()
	cred := Credential{Username: "alice", Password: "hunter2"}
	got := cred.GoString()
	if strings.Contains(got, "hunter2") {
		t.Errorf("GoString() leaked the password: %q", got)
	}
	if !strings.Contains(got, "alice") {
		t.Errorf("GoString() = %q, want it to contain the username", got)
	}
}

func TestRedact(t *testing.T) {
	t.Parallel()
	const secret = "hunter2"
	tests := []struct {
		name        string
		in          string
		want        string
		mustContain string
	}{
		{
			name: "env assignment",
			in:   "DOCKHAND_REGISTRY_PASS=" + secret,
			want: "DOCKHAND_REGISTRY_PASS=xxxxx",
		},
		{
			name: "key value",
			in:   "password: " + secret,
			want: "password: xxxxx",
		},
		{
			name: "json",
			in:   `{"username":"alice","password":"` + secret + `"}`,
			want: `{"username":"alice","password":"xxxxx"}`,
		},
		{
			name:        "url user info",
			in:          "tcp://alice:" + secret + "@example.com:2375",
			want:        "tcp://alice:xxxxx@example.com:2375",
			mustContain: "example.com:2375",
		},
		{
			name: "bearer token",
			in:   "Authorization: Bearer abcdef123456789",
			want: "Authorization: xxxxx xxxxx",
		},
		{
			name: "registry auth header",
			in:   "X-Registry-Auth: eyJ1c2VybmFtZSI6ImFsaWNlIn0=",
			want: "X-Registry-Auth: xxxxx",
		},
		{
			name: "harmless text untouched",
			in:   "pulling image nginx:latest from ghcr.io",
			want: "pulling image nginx:latest from ghcr.io",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Redact(tt.in)
			if got != tt.want {
				t.Errorf("Redact(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if strings.Contains(got, secret) {
				t.Errorf("Redact(%q) leaked the secret: %q", tt.in, got)
			}
			if strings.Contains(got, "abcdef123456789") {
				t.Errorf("Redact(%q) leaked the token: %q", tt.in, got)
			}
			if tt.mustContain != "" && !strings.Contains(got, tt.mustContain) {
				t.Errorf("Redact(%q) = %q, want it to contain %q", tt.in, got, tt.mustContain)
			}
		})
	}
}

func TestAuthHeader(t *testing.T) {
	t.Parallel()
	cred := Credential{Username: "alice", Password: "s3cret"}
	header := AuthHeader(cred)
	if header == "" {
		t.Fatal("AuthHeader() = empty, want a blob")
	}
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		t.Fatalf("AuthHeader() is not standard base64: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("AuthHeader() JSON is invalid: %v", err)
	}
	want := map[string]string{"username": "alice", "password": "s3cret"}
	if len(got) != len(want) {
		t.Fatalf("AuthHeader() fields = %#v, want %#v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("AuthHeader()[%q] = %q, want %q", k, got[k], v)
		}
	}
}

func TestAuthHeaderZero(t *testing.T) {
	t.Parallel()
	if got := AuthHeader(Credential{}); got != "" {
		t.Errorf("AuthHeader(zero) = %q, want empty", got)
	}
	if got := AuthHeader(Credential{Username: "alice"}); got == "" {
		t.Error("AuthHeader(username only) = empty, want a blob")
	}
}
