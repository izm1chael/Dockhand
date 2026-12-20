// Package imageverify verifies cosign container image signatures fully
// in-process, without shelling out to a cosign binary.
//
// Callers enable verification through Config.Enabled and construct a Verifier
// with New. When Enabled is false, New returns a Noop verifier, so callers can
// use the same code path whether or not verification is configured.
//
// The trust policy decides which signatures count as valid:
//
//   - Keyless (the default when PublicKey is empty): a signature is trusted
//     only if it carries a Fulcio certificate whose Subject Alternative Name
//     matches Config.Identity and whose OIDC issuer extension matches
//     Config.Issuer. The certificate chain and the Rekor transparency log
//     entry are checked against sigstore-go's TUF-backed trusted root for the
//     public Sigstore instance.
//   - Key-based: when Config.PublicKey points at a PEM public key, a signature
//     is trusted only if it was produced by that key. This mode needs no
//     network access for trust material.
//
// In both modes the signed payload must name the digest of the image being
// verified, so a valid signature for a different image is rejected.
//
// Signatures are read from the legacy cosign artifact stored under the tag
// sha256-<digest>.sig in the image's repository. By default the trusted root is
// fetched from Sigstore's TUF repository and cached for a day. WithTrustRoot
// injects trusted material instead (for tests or private Sigstore deployments),
// and WithSignatureFetcher injects the registry access.
package imageverify

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
)

// DefaultTimeout bounds a single verification, including registry access and
// trusted root refresh.
const DefaultTimeout = 60 * time.Second

// trustRootTTL is how long a fetched Sigstore trusted root is reused before it
// is refreshed from TUF.
const trustRootTTL = 24 * time.Hour

// Config controls image signature verification.
type Config struct {
	// Enabled turns verification on. When false, Verify always succeeds.
	Enabled bool
	// Identity is the expected keyless certificate identity (for example an
	// email address or a workflow URL).
	Identity string
	// Issuer is the expected OIDC issuer for keyless verification.
	Issuer string
	// PublicKey is a path to a PEM public key for key-based verification.
	// When set it takes precedence over Identity and Issuer.
	PublicKey string
	// Timeout bounds a single verification (default DefaultTimeout).
	Timeout time.Duration
}

// Verifier checks that an image reference is signed by a trusted party.
type Verifier interface {
	// Verify returns nil when imageRef carries a signature that satisfies the
	// configured trust policy.
	Verify(ctx context.Context, imageRef string) error
}

// Noop is the verifier used when verification is disabled.
type Noop struct{}

// Verify always succeeds.
func (Noop) Verify(context.Context, string) error { return nil }

// Option customizes the Verifier returned by NewWithOptions.
type Option func(*options)

type options struct {
	trustRoot root.TrustedMaterial
	fetcher   SignatureFetcher
}

// WithTrustRoot injects the Sigstore trusted material used for keyless
// verification instead of fetching it from TUF. Tests and private Sigstore
// deployments can use it to avoid network access.
func WithTrustRoot(tm root.TrustedMaterial) Option {
	return func(o *options) { o.trustRoot = tm }
}

// WithSignatureFetcher injects the source of cosign signature artifacts.
// Tests can use it to serve fixtures instead of talking to a registry.
func WithSignatureFetcher(f SignatureFetcher) Option {
	return func(o *options) { o.fetcher = f }
}

// New builds a Verifier from cfg.
func New(cfg Config) (Verifier, error) {
	return NewWithOptions(cfg)
}

// NewWithOptions builds a Verifier from cfg and opts. When verification is
// enabled the configuration must describe a trust policy: either a readable
// PEM public key or both an identity and an OIDC issuer.
func NewWithOptions(cfg Config, opts ...Option) (Verifier, error) {
	if !cfg.Enabled {
		return Noop{}, nil
	}

	var o options
	for _, opt := range opts {
		opt(&o)
	}

	v := &verifier{
		identity:  strings.TrimSpace(cfg.Identity),
		issuer:    strings.TrimSpace(cfg.Issuer),
		timeout:   cfg.Timeout,
		fetcher:   o.fetcher,
		trustRoot: o.trustRoot,
	}
	if v.timeout <= 0 {
		v.timeout = DefaultTimeout
	}
	if v.fetcher == nil {
		v.fetcher = newRegistryFetcher()
	}

	if cfg.PublicKey != "" {
		keyMaterial, hint, err := loadKeyMaterial(cfg.PublicKey)
		if err != nil {
			return nil, err
		}
		v.keyMaterial = keyMaterial
		v.keyHint = hint
		return v, nil
	}

	if v.identity == "" || v.issuer == "" {
		return nil, errors.New("image verification needs either a public key or both identity and issuer")
	}
	return v, nil
}

// loadKeyMaterial reads a PEM public key and wraps it in Sigstore trusted
// material. The returned hint identifies the key inside a Sigstore bundle.
func loadKeyMaterial(path string) (root.TrustedMaterial, string, error) {
	// Confine the read to the key file's directory.
	dirRoot, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, "", fmt.Errorf("open image verification key directory %q: %w", filepath.Dir(path), err)
	}
	defer func() { _ = dirRoot.Close() }()
	f, err := dirRoot.Open(filepath.Base(path))
	if err != nil {
		return nil, "", fmt.Errorf("read image verification public key %q: %w", path, err)
	}
	pemBytes, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		return nil, "", fmt.Errorf("read image verification public key %q: %w", path, err)
	}
	pub, err := cryptoutils.UnmarshalPEMToPublicKey(pemBytes)
	if err != nil {
		return nil, "", fmt.Errorf("parse image verification public key %q: %w", path, err)
	}
	keyVerifier, err := signature.LoadDefaultVerifier(pub)
	if err != nil {
		return nil, "", fmt.Errorf("load image verification public key %q: %w", path, err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, "", fmt.Errorf("encode image verification public key %q: %w", path, err)
	}
	sum := sha256.Sum256(der)
	hint := hex.EncodeToString(sum[:])
	material := root.NewTrustedPublicKeyMaterialFromMapping(map[string]*root.ExpiringKey{
		hint: root.NewExpiringKey(keyVerifier, time.Time{}, time.Time{}),
	})
	return material, hint, nil
}

type verifier struct {
	identity string
	issuer   string
	timeout  time.Duration
	fetcher  SignatureFetcher
	// trustRoot is injected trusted material; when nil the root is fetched
	// from TUF on demand.
	trustRoot   root.TrustedMaterial
	keyMaterial root.TrustedMaterial
	keyHint     string

	mu         sync.Mutex
	cachedRoot root.TrustedMaterial
	fetchedAt  time.Time
}

// Verify fetches the cosign signature artifact for imageRef and accepts it if
// any signature satisfies the trust policy.
func (v *verifier) Verify(ctx context.Context, imageRef string) error {
	if strings.TrimSpace(imageRef) == "" {
		return errors.New("verify image: empty image reference")
	}
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()

	artifact, err := v.fetcher.Fetch(ctx, imageRef)
	if err != nil {
		return fmt.Errorf("fetch image signatures for %s: %w", imageRef, err)
	}
	if artifact == nil || len(artifact.Signatures) == 0 {
		return fmt.Errorf("image %s has no signatures", imageRef)
	}

	var errs []error
	for i, sig := range artifact.Signatures {
		if err := v.verifySignature(ctx, artifact.Digest, sig); err != nil {
			errs = append(errs, fmt.Errorf("signature %d: %w", i, err))
			continue
		}
		return nil
	}
	return fmt.Errorf("image signature verification failed for %s: %w", imageRef, errors.Join(errs...))
}
