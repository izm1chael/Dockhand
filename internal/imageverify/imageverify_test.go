package imageverify

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
)

const (
	testIdentity = "id@example.com"
	testIssuer   = "https://issuer.example"
	testDigest   = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type fetcherFunc func(ctx context.Context, imageRef string) (*SignatureArtifact, error)

func (f fetcherFunc) Fetch(ctx context.Context, imageRef string) (*SignatureArtifact, error) {
	return f(ctx, imageRef)
}

func staticFetcher(a *SignatureArtifact) SignatureFetcher {
	return fetcherFunc(func(context.Context, string) (*SignatureArtifact, error) { return a, nil })
}

func testPayload(t *testing.T, imageDigest string) []byte {
	t.Helper()
	return []byte(fmt.Sprintf(`{"critical":{"identity":{"docker-reference":"app"},"image":{"docker-manifest-digest":%q},"type":"cosign container image signature"},"optional":null}`, imageDigest))
}

// keylessFixture builds a VirtualSigstore and a matching signature artifact.
func keylessFixture(t *testing.T, integratedTime time.Time) (*ca.VirtualSigstore, *SignatureArtifact) {
	t.Helper()
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("NewVirtualSigstore: %v", err)
	}
	payload := testPayload(t, testDigest)
	entity, err := vs.SignAtTime(testIdentity, testIssuer, payload, integratedTime)
	if err != nil {
		t.Fatalf("SignAtTime: %v", err)
	}
	verification, err := entity.VerificationContent()
	if err != nil {
		t.Fatalf("VerificationContent: %v", err)
	}
	signature, err := entity.SignatureContent()
	if err != nil {
		t.Fatalf("SignatureContent: %v", err)
	}
	entries, err := entity.TlogEntries()
	if err != nil || len(entries) != 1 {
		t.Fatalf("TlogEntries: %v (%d entries)", err, len(entries))
	}
	tle := entries[0].TransparencyLogEntry()
	set, err := vs.RekorSignPayload(tlog.RekorPayload{
		Body:           base64.StdEncoding.EncodeToString(tle.CanonicalizedBody),
		IntegratedTime: tle.IntegratedTime,
		LogIndex:       tle.LogIndex,
		LogID:          hex.EncodeToString(tle.LogId.KeyId),
	})
	if err != nil {
		t.Fatalf("RekorSignPayload: %v", err)
	}
	return vs, &SignatureArtifact{
		Digest: digest.Digest(testDigest),
		Signatures: []SignatureLayer{{
			Payload:     payload,
			Signature:   signature.Signature(),
			Certificate: verification.Certificate(),
			Rekor: &RekorBundle{
				SignedEntryTimestamp: set,
				Body:                 tle.CanonicalizedBody,
				IntegratedTime:       tle.IntegratedTime,
				LogIndex:             tle.LogIndex,
				LogID:                tle.LogId.KeyId,
			},
		}},
	}
}

func newVerifier(t *testing.T, cfg Config, fetcher SignatureFetcher, tm root.TrustedMaterial) Verifier {
	t.Helper()
	opts := []Option{WithSignatureFetcher(fetcher)}
	if tm != nil {
		opts = append(opts, WithTrustRoot(tm))
	}
	v, err := NewWithOptions(cfg, opts...)
	if err != nil {
		t.Fatalf("NewWithOptions: %v", err)
	}
	return v
}

func keylessConfig() Config {
	return Config{Enabled: true, Identity: testIdentity, Issuer: testIssuer}
}

func TestNewDisabledIsNoop(t *testing.T) {
	v, err := New(Config{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, ok := v.(Noop); !ok {
		t.Fatalf("New(Config{}) = %T, want Noop", v)
	}
	if err := v.Verify(context.Background(), "anything"); err != nil {
		t.Fatalf("noop verify should succeed: %v", err)
	}
}

func TestNewRequiresTrustPolicy(t *testing.T) {
	if _, err := New(Config{Enabled: true}); err == nil {
		t.Fatal("expected error without identity/issuer or public key")
	}
	if _, err := New(Config{Enabled: true, Identity: testIdentity}); err == nil {
		t.Fatal("expected error without issuer")
	}
	if _, err := New(Config{Enabled: true, Identity: testIdentity, Issuer: testIssuer}); err != nil {
		t.Fatalf("keyless config should be valid: %v", err)
	}
}

func TestNewLoadsPublicKey(t *testing.T) {
	if _, err := New(Config{Enabled: true, PublicKey: filepath.Join(t.TempDir(), "missing.pub")}); err == nil {
		t.Fatal("expected error for a missing public key")
	}

	bad := filepath.Join(t.TempDir(), "bad.pub")
	if err := os.WriteFile(bad, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Enabled: true, PublicKey: bad}); err == nil {
		t.Fatal("expected error for an invalid public key")
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes, err := cryptoutils.MarshalPublicKeyToPEM(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(t.TempDir(), "cosign.pub")
	if err := os.WriteFile(good, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Enabled: true, PublicKey: good}); err != nil {
		t.Fatalf("valid public key should be accepted: %v", err)
	}
}

func TestVerifyEmptyImage(t *testing.T) {
	fetcher := fetcherFunc(func(context.Context, string) (*SignatureArtifact, error) {
		t.Fatal("fetcher must not be called for an empty image")
		return nil, nil
	})
	v := newVerifier(t, keylessConfig(), fetcher, nil)
	if err := v.Verify(context.Background(), "  "); err == nil {
		t.Fatal("expected error for an empty image reference")
	}
}

func TestVerifyNoSignatures(t *testing.T) {
	v := newVerifier(t, keylessConfig(), staticFetcher(&SignatureArtifact{Digest: testDigest}), nil)
	err := v.Verify(context.Background(), "app:1.0")
	if err == nil || !strings.Contains(err.Error(), "no signatures") {
		t.Fatalf("expected no-signatures error, got %v", err)
	}
}

func TestVerifyFetchError(t *testing.T) {
	boom := errors.New("boom")
	fetcher := fetcherFunc(func(context.Context, string) (*SignatureArtifact, error) { return nil, boom })
	v := newVerifier(t, keylessConfig(), fetcher, nil)
	err := v.Verify(context.Background(), "app:1.0")
	if !errors.Is(err, boom) {
		t.Fatalf("expected fetch error to be wrapped, got %v", err)
	}
}

func TestVerifyKeylessSuccess(t *testing.T) {
	vs, artifact := keylessFixture(t, time.Now().Add(time.Second))
	v := newVerifier(t, keylessConfig(), staticFetcher(artifact), vs)
	if err := v.Verify(context.Background(), "app:1.0"); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyIdentityMismatch(t *testing.T) {
	vs, artifact := keylessFixture(t, time.Now().Add(time.Second))
	cfg := keylessConfig()
	cfg.Identity = "other@example.com"
	v := newVerifier(t, cfg, staticFetcher(artifact), vs)
	err := v.Verify(context.Background(), "app:1.0")
	if err == nil || !strings.Contains(err.Error(), "CertificateIdentity") {
		t.Fatalf("expected certificate identity error, got %v", err)
	}
}

func TestVerifyIssuerMismatch(t *testing.T) {
	vs, artifact := keylessFixture(t, time.Now().Add(time.Second))
	cfg := keylessConfig()
	cfg.Issuer = "https://other.example"
	v := newVerifier(t, cfg, staticFetcher(artifact), vs)
	err := v.Verify(context.Background(), "app:1.0")
	if err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("expected issuer error, got %v", err)
	}
}

func TestVerifyBadSignature(t *testing.T) {
	vs, artifact := keylessFixture(t, time.Now().Add(time.Second))
	bad := *artifact
	bad.Signatures = append([]SignatureLayer(nil), artifact.Signatures...)
	bad.Signatures[0].Signature = append([]byte(nil), artifact.Signatures[0].Signature...)
	bad.Signatures[0].Signature[0] ^= 0xff

	v := newVerifier(t, keylessConfig(), staticFetcher(&bad), vs)
	if err := v.Verify(context.Background(), "app:1.0"); err == nil {
		t.Fatal("expected tampered signature to be rejected")
	}
}

func TestVerifyExpiredCertificate(t *testing.T) {
	// The fixture certificate is only valid for ten minutes around now, so a
	// Rekor integrated time half an hour ago falls outside its validity.
	vs, artifact := keylessFixture(t, time.Now().Add(-30*time.Minute))
	v := newVerifier(t, keylessConfig(), staticFetcher(artifact), vs)
	err := v.Verify(context.Background(), "app:1.0")
	if err == nil || !strings.Contains(err.Error(), "certificate validity") {
		t.Fatalf("expected certificate validity error, got %v", err)
	}
}

func TestVerifyDigestMismatch(t *testing.T) {
	vs, artifact := keylessFixture(t, time.Now().Add(time.Second))
	other := "sha256:" + strings.Repeat("b", 64)
	bad := *artifact
	bad.Signatures = append([]SignatureLayer(nil), artifact.Signatures...)
	bad.Signatures[0].Payload = testPayload(t, other)

	v := newVerifier(t, keylessConfig(), staticFetcher(&bad), vs)
	err := v.Verify(context.Background(), "app:1.0")
	if err == nil || !strings.Contains(err.Error(), "want "+testDigest) {
		t.Fatalf("expected digest mismatch error, got %v", err)
	}
}

func TestVerifyKeylessWithoutRekor(t *testing.T) {
	vs, artifact := keylessFixture(t, time.Now().Add(time.Second))
	bad := *artifact
	bad.Signatures = append([]SignatureLayer(nil), artifact.Signatures...)
	bad.Signatures[0].Rekor = nil

	v := newVerifier(t, keylessConfig(), staticFetcher(&bad), vs)
	err := v.Verify(context.Background(), "app:1.0")
	if err == nil || !strings.Contains(err.Error(), "Rekor") {
		t.Fatalf("expected missing Rekor error, got %v", err)
	}
}

func newKeyFixture(t *testing.T) (Config, *SignatureArtifact, *ecdsa.PrivateKey) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes, err := cryptoutils.MarshalPublicKeyToPEM(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cosign.pub")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	payload := testPayload(t, testDigest)
	sum := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, priv, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return Config{Enabled: true, PublicKey: path}, &SignatureArtifact{
		Digest:     digest.Digest(testDigest),
		Signatures: []SignatureLayer{{Payload: payload, Signature: sig}},
	}, priv
}

func TestVerifyKeyBased(t *testing.T) {
	cfg, artifact, _ := newKeyFixture(t)
	v := newVerifier(t, cfg, staticFetcher(artifact), nil)
	if err := v.Verify(context.Background(), "app:1.0"); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerifyKeyBasedWrongKey(t *testing.T) {
	cfg, artifact, _ := newKeyFixture(t)
	other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes, err := cryptoutils.MarshalPublicKeyToPEM(other.Public())
	if err != nil {
		t.Fatal(err)
	}
	otherPath := filepath.Join(t.TempDir(), "other.pub")
	if err := os.WriteFile(otherPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.PublicKey = otherPath

	v := newVerifier(t, cfg, staticFetcher(artifact), nil)
	if err := v.Verify(context.Background(), "app:1.0"); err == nil {
		t.Fatal("expected signature from another key to be rejected")
	}
}

func TestVerifyHonorsTimeout(t *testing.T) {
	fetcher := fetcherFunc(func(ctx context.Context, _ string) (*SignatureArtifact, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	cfg := keylessConfig()
	cfg.Timeout = 20 * time.Millisecond
	v := newVerifier(t, cfg, fetcher, nil)

	start := time.Now()
	err := v.Verify(context.Background(), "app:1.0")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("verification did not respect the timeout: %s", elapsed)
	}
}

func TestVerifyHonorsCancellation(t *testing.T) {
	fetcher := fetcherFunc(func(ctx context.Context, _ string) (*SignatureArtifact, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	v := newVerifier(t, keylessConfig(), fetcher, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := v.Verify(ctx, "app:1.0")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context canceled, got %v", err)
	}
}

func TestSignatureTag(t *testing.T) {
	got := signatureTag(digest.Digest(testDigest))
	want := "sha256-" + strings.Repeat("a", 64) + ".sig"
	if got != want {
		t.Fatalf("signatureTag = %q, want %q", got, want)
	}
}

func TestParseRekorBundle(t *testing.T) {
	body := []byte("entry body")
	set := []byte("entry timestamp")
	logID := []byte{0x01, 0x02}
	raw := fmt.Sprintf(`{"SignedEntryTimestamp":%q,"Payload":{"body":%q,"integratedTime":42,"logIndex":7,"logID":%q}}`,
		base64.StdEncoding.EncodeToString(set),
		base64.StdEncoding.EncodeToString(body),
		hex.EncodeToString(logID))
	rb, err := parseRekorBundle([]byte(raw))
	if err != nil {
		t.Fatalf("parseRekorBundle: %v", err)
	}
	if string(rb.SignedEntryTimestamp) != string(set) || string(rb.Body) != string(body) ||
		rb.IntegratedTime != 42 || rb.LogIndex != 7 || string(rb.LogID) != string(logID) {
		t.Fatalf("unexpected parsed bundle: %+v", rb)
	}
	if _, err := parseRekorBundle([]byte(`{`)); err == nil {
		t.Fatal("expected error for malformed bundle")
	}
}

func TestParseSignatureLayer(t *testing.T) {
	sig := []byte("signature")
	layer, err := parseSignatureLayer([]byte("payload"), map[string]string{
		annotationSignature: base64.StdEncoding.EncodeToString(sig),
	})
	if err != nil {
		t.Fatalf("parseSignatureLayer: %v", err)
	}
	if layer == nil || string(layer.Signature) != string(sig) || string(layer.Payload) != "payload" {
		t.Fatalf("unexpected layer: %+v", layer)
	}

	empty, err := parseSignatureLayer([]byte("payload"), map[string]string{})
	if err != nil || empty != nil {
		t.Fatalf("layer without a signature = %v, %v; want nil, nil", empty, err)
	}

	if _, err := parseSignatureLayer(nil, map[string]string{annotationSignature: "!!!"}); err == nil {
		t.Fatal("expected error for an invalid signature encoding")
	}
}
