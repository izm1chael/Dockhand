package semver

import (
	"bytes"
	"context"
	"strings"
	"testing"

	mvc "github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/rs/zerolog"

	"github.com/dockhand/dockhand/internal/logging"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func mustConstraint(t *testing.T, policy string) *mvc.Constraints {
	t.Helper()
	c, err := parseConstraint(policy)
	if err != nil {
		t.Fatalf("parseConstraint(%q): %v", policy, err)
	}
	return c
}

func resolverWithTags(tags []string) *Resolver {
	r := NewResolver()
	r.tagLister = func(context.Context, name.Repository, authn.Keychain) ([]string, error) {
		return tags, nil
	}
	return r
}

func TestSelectHighestTag_MatchesHighest(t *testing.T) {
	tags := []string{"1.0.0", "1.2.3", "1.1.5", "not-semver", "2.0.0"}
	tag, err := selectHighestTag(tags, mustConstraint(t, "1.x"), "")
	if err != nil {
		t.Fatalf("selectHighestTag returned error: %v", err)
	}
	if tag != "1.2.3" {
		t.Fatalf("expected highest matching tag 1.2.3, got %s", tag)
	}
}

func TestSelectHighestTag_NoMatch(t *testing.T) {
	tags := []string{"0.1.0", "0.2.0"}
	if _, err := selectHighestTag(tags, mustConstraint(t, "1.x"), ""); err == nil {
		t.Fatalf("expected error when no tags match constraint")
	}
}

func TestSelectHighestTag_VariantSuffix(t *testing.T) {
	tags := []string{
		"1.24-alpine", "1.25", "1.25-alpine", "1.26-alpine",
		"1.26-slim", "1.27-alpine", "2.0-alpine", "not-semver",
	}
	c := mustConstraint(t, "1.x")
	cases := []struct {
		suffix string
		want   string
	}{
		{"-alpine", "1.27-alpine"},
		{"-slim", "1.26-slim"},
		{"", "1.25"},
	}
	for _, tc := range cases {
		tag, err := selectHighestTag(tags, c, tc.suffix)
		if err != nil {
			t.Fatalf("suffix %q: selectHighestTag returned error: %v", tc.suffix, err)
		}
		if tag != tc.want {
			t.Fatalf("suffix %q: expected %s, got %s", tc.suffix, tc.want, tag)
		}
	}
}

func TestSelectHighestTag_PlainAndVariantDoNotMix(t *testing.T) {
	c := mustConstraint(t, "1.x")
	if _, err := selectHighestTag([]string{"1.25-alpine", "1.26-slim"}, c, ""); err == nil {
		t.Fatalf("expected plain tag not to match variant tags")
	}
	if _, err := selectHighestTag([]string{"1.25", "1.26"}, c, "-alpine"); err == nil {
		t.Fatalf("expected variant tag not to match plain tags")
	}
}

func TestSplitTagVariant(t *testing.T) {
	cases := []struct {
		tag         string
		wantVersion string
		wantSuffix  string
	}{
		{"1.25-alpine", "1.25", "-alpine"},
		{"1.25.3-slim", "1.25.3", "-slim"},
		{"v2-alpine", "v2", "-alpine"},
		{"1.2.3-rc1", "1.2.3", "-rc1"},
		{"1.25", "1.25", ""},
		{"1.2.3+build", "1.2.3+build", ""},
		{"alpine", "alpine", ""},
		{"latest", "latest", ""},
	}
	for _, tc := range cases {
		version, suffix := splitTagVariant(tc.tag)
		if version != tc.wantVersion || suffix != tc.wantSuffix {
			t.Fatalf("splitTagVariant(%q) = (%q, %q), want (%q, %q)",
				tc.tag, version, suffix, tc.wantVersion, tc.wantSuffix)
		}
	}
}

func TestParseTagVersion(t *testing.T) {
	cases := []struct {
		tag  string
		want bool
	}{
		{"1", true},
		{"v1", true},
		{"1.25", true},
		{"1.25.3", true},
		{"1.25.3-rc1", true},
		{"alpine", false},
		{"alpine3.19", false},
		{"sha-256", false},
		{"latest", false},
	}
	for _, tc := range cases {
		if _, ok := parseTagVersion(tc.tag); ok != tc.want {
			t.Fatalf("parseTagVersion(%q) ok = %v, want %v", tc.tag, ok, tc.want)
		}
	}
}

func TestSplitImageString(t *testing.T) {
	cases := []struct {
		image      string
		wantRepo   string
		wantTag    string
		wantDigest string
	}{
		{"postgres:14.1", "postgres", "14.1", ""},
		{"postgres", "postgres", "", ""},
		{"registry.example.com:5000/team/app", "registry.example.com:5000/team/app", "", ""},
		{"registry.example.com:5000/team/app:1.2", "registry.example.com:5000/team/app", "1.2", ""},
		{"postgres@" + testDigest, "postgres", "", testDigest},
		{"nginx:1.25-alpine@" + testDigest, "nginx", "1.25-alpine", testDigest},
	}
	for _, tc := range cases {
		repo, tag, digest := splitImageString(tc.image)
		if repo != tc.wantRepo || tag != tc.wantTag || digest != tc.wantDigest {
			t.Fatalf("splitImageString(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.image, repo, tag, digest, tc.wantRepo, tc.wantTag, tc.wantDigest)
		}
	}
}

func TestResolve_PreservesRepositorySpelling(t *testing.T) {
	cases := []struct {
		image  string
		tags   []string
		policy string
		want   string
	}{
		{"postgres:14.1", []string{"14.5", "13.0"}, "14.x", "postgres:14.5"},
		{"index.docker.io/library/postgres:14.1", []string{"14.5"}, "14.x", "index.docker.io/library/postgres:14.5"},
		{"registry.example.com:5000/team/app:1.2.3", []string{"1.2.4"}, "1.x", "registry.example.com:5000/team/app:1.2.4"},
		{"postgres", []string{"14.5"}, "14.x", "postgres:14.5"},
	}
	for _, tc := range cases {
		got, err := resolverWithTags(tc.tags).Resolve(context.Background(), tc.image, tc.policy)
		if err != nil {
			t.Fatalf("Resolve(%q, %q): %v", tc.image, tc.policy, err)
		}
		if got != tc.want {
			t.Fatalf("Resolve(%q, %q) = %q, want %q", tc.image, tc.policy, got, tc.want)
		}
	}
}

func TestResolve_PreservesVariantSuffix(t *testing.T) {
	tags := []string{"1.25", "1.25-alpine", "1.26-alpine", "1.26-slim", "1.27-alpine"}
	r := resolverWithTags(tags)
	cases := []struct {
		image string
		want  string
	}{
		{"nginx:1.25-alpine", "nginx:1.27-alpine"},
		{"nginx:1.25-slim", "nginx:1.26-slim"},
		{"nginx:1.25", "nginx:1.25"},
	}
	for _, tc := range cases {
		got, err := r.Resolve(context.Background(), tc.image, "1.x")
		if err != nil {
			t.Fatalf("Resolve(%q): %v", tc.image, err)
		}
		if got != tc.want {
			t.Fatalf("Resolve(%q) = %q, want %q", tc.image, got, tc.want)
		}
	}
}

func TestResolve_DigestReferenceReturnsTag(t *testing.T) {
	r := resolverWithTags([]string{"14.5", "14.6"})
	got, err := r.Resolve(context.Background(), "postgres@"+testDigest, "14.x")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != "postgres:14.6" {
		t.Fatalf("expected digest reference to resolve to tag postgres:14.6, got %q", got)
	}
}

func TestResolve_TaggedDigestPreservesVariant(t *testing.T) {
	r := resolverWithTags([]string{"1.25-alpine", "1.26-alpine"})
	got, err := r.Resolve(context.Background(), "nginx:1.24-alpine@"+testDigest, "1.x")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != "nginx:1.26-alpine" {
		t.Fatalf("expected nginx:1.26-alpine, got %q", got)
	}
}

func TestResolve_DigestReferenceLogsReplacement(t *testing.T) {
	var buf bytes.Buffer
	old := logging.Log
	logging.Log = zerolog.New(&buf)
	defer func() { logging.Log = old }()

	r := resolverWithTags([]string{"14.5"})
	if _, err := r.Resolve(context.Background(), "postgres@"+testDigest, "14.x"); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !strings.Contains(buf.String(), "digest") {
		t.Fatalf("expected a log line mentioning the digest, got %q", buf.String())
	}
}

func TestResolve_NoMatchErrorIsActionable(t *testing.T) {
	r := resolverWithTags([]string{"0.1.0"})
	_, err := r.Resolve(context.Background(), "postgres:14.1", "14.x")
	if err == nil {
		t.Fatalf("expected error when no tags match")
	}
	msg := err.Error()
	for _, want := range []string{"postgres", "14.x", "no tags"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error %q does not mention %q", msg, want)
		}
	}
}

func TestResolve_SkipsUnparseableTags(t *testing.T) {
	r := resolverWithTags([]string{"latest", "sha-256", "alpine3.19", "14.5"})
	got, err := r.Resolve(context.Background(), "postgres:14.1", "14.x")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != "postgres:14.5" {
		t.Fatalf("expected postgres:14.5, got %q", got)
	}
}

func TestResolve_InvalidPolicy(t *testing.T) {
	if _, err := resolverWithTags(nil).Resolve(context.Background(), "postgres:14.1", "not a constraint"); err == nil {
		t.Fatalf("expected error for invalid policy")
	}
}

func TestResolve_InvalidImage(t *testing.T) {
	if _, err := resolverWithTags(nil).Resolve(context.Background(), "NOT VALID IMAGE", "1.x"); err == nil {
		t.Fatalf("expected error for invalid image reference")
	}
}

func TestNewResolverWithAuth(t *testing.T) {
	r := NewResolverWithAuth("user", "pass")
	if r.tagLister == nil {
		t.Fatalf("expected tagLister to be set")
	}
	repo, err := parseRepo("example.com/foo/bar:1.2.3")
	if err != nil {
		t.Fatalf("parseRepo: %v", err)
	}
	auth, err := r.keychain.Resolve(repo)
	if err != nil {
		t.Fatalf("keychain.Resolve: %v", err)
	}
	basic, ok := auth.(*authn.Basic)
	if !ok {
		t.Fatalf("expected *authn.Basic, got %T", auth)
	}
	if basic.Username != "user" || basic.Password != "pass" {
		t.Fatalf("unexpected credentials: %#v", basic)
	}
}

func TestNewResolverUsesDefaultKeychain(t *testing.T) {
	r := NewResolver()
	if r.keychain != authn.DefaultKeychain {
		t.Fatalf("expected NewResolver to use authn.DefaultKeychain")
	}
	if r.tagLister == nil {
		t.Fatalf("expected tagLister to be set")
	}
}

func TestNewResolverWithKeychain(t *testing.T) {
	keychain := staticKeychain{auth: &authn.Basic{Username: "user", Password: "pass"}}
	r := NewResolverWithKeychain(keychain)
	if r.tagLister == nil {
		t.Fatalf("expected tagLister to be set")
	}
	repo, err := parseRepo("example.com/foo/bar:1.2.3")
	if err != nil {
		t.Fatalf("parseRepo: %v", err)
	}
	auth, err := r.keychain.Resolve(repo)
	if err != nil {
		t.Fatalf("keychain.Resolve: %v", err)
	}
	basic, ok := auth.(*authn.Basic)
	if !ok {
		t.Fatalf("expected *authn.Basic, got %T", auth)
	}
	if basic.Username != "user" || basic.Password != "pass" {
		t.Fatalf("unexpected credentials: %#v", basic)
	}
}

func TestNewResolverWithKeychainNilUsesDefault(t *testing.T) {
	r := NewResolverWithKeychain(nil)
	if r.keychain != authn.DefaultKeychain {
		t.Fatalf("expected a nil keychain to fall back to authn.DefaultKeychain")
	}
	if r.tagLister == nil {
		t.Fatalf("expected tagLister to be set")
	}
}

func TestParseRepo_Valid(t *testing.T) {
	repo, err := parseRepo("example.com/foo/bar:1.2.3")
	if err != nil {
		t.Fatalf("parseRepo failed: %v", err)
	}
	if repo.Name() == "" {
		t.Fatalf("expected non-empty repo name")
	}
}

func FuzzParseTagVersion(f *testing.F) {
	for _, s := range []string{"1.2.3", "v1.2.3", "1.2", "1.2.3-alpine", "alpine3.19", "sha-256", "latest", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, tag string) {
		v, ok := parseTagVersion(tag)
		if ok && v == nil {
			t.Fatalf("parseTagVersion(%q) returned ok with a nil version", tag)
		}
		if ok && v.String() == "" {
			t.Fatalf("parseTagVersion(%q) returned an empty version string", tag)
		}
	})
}
