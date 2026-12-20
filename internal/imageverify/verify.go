package imageverify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/opencontainers/go-digest"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// simpleSigningPayload is the subset of cosign's simple signing payload that
// binds a signature to an image.
type simpleSigningPayload struct {
	Critical struct {
		Image struct {
			DockerManifestDigest string `json:"docker-manifest-digest"`
		} `json:"image"`
	} `json:"critical"`
}

// payloadImageDigest extracts the image digest named by a cosign simple
// signing payload.
func payloadImageDigest(payload []byte) (string, error) {
	var p simpleSigningPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", fmt.Errorf("parse signature payload: %w", err)
	}
	d := p.Critical.Image.DockerManifestDigest
	if d == "" {
		return "", errors.New("signature payload does not name an image digest")
	}
	return d, nil
}

func (v *verifier) verifySignature(ctx context.Context, imageDigest digest.Digest, sig SignatureLayer) error {
	signedDigest, err := payloadImageDigest(sig.Payload)
	if err != nil {
		return err
	}
	if signedDigest != imageDigest.String() {
		return fmt.Errorf("signature payload names image digest %s, want %s", signedDigest, imageDigest)
	}

	pb, err := sig.toBundleProto(v.keyHint)
	if err != nil {
		return err
	}
	entity, err := bundle.NewBundle(pb)
	if err != nil {
		return fmt.Errorf("build signature bundle: %w", err)
	}

	var (
		trustedMaterial root.TrustedMaterial
		verifierOpts    []verify.VerifierOption
		policyOpts      []verify.PolicyOption
	)
	if sig.Certificate != nil {
		if sig.Rekor == nil {
			return errors.New("keyless signature has no Rekor bundle to establish a signing time")
		}
		trustedMaterial, err = v.trustedMaterial(ctx)
		if err != nil {
			return err
		}
		identity, err := verify.NewShortCertificateIdentity(v.issuer, "", v.identity, "")
		if err != nil {
			return fmt.Errorf("build certificate identity: %w", err)
		}
		verifierOpts = append(verifierOpts, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
		policyOpts = append(policyOpts, verify.WithCertificateIdentity(identity))
	} else {
		if v.keyMaterial == nil {
			return errors.New("signature has no certificate and no public key is configured")
		}
		trustedMaterial = v.keyMaterial
		verifierOpts = append(verifierOpts, verify.WithNoObserverTimestamps())
		if sig.Rekor != nil {
			verifierOpts = append(verifierOpts, verify.WithTransparencyLog(1))
		}
		policyOpts = append(policyOpts, verify.WithKey())
	}

	verifier, err := verify.NewVerifier(trustedMaterial, verifierOpts...)
	if err != nil {
		return fmt.Errorf("build signature verifier: %w", err)
	}
	policy := verify.NewPolicy(verify.WithArtifact(bytes.NewReader(sig.Payload)), policyOpts...)
	_, err = verifier.Verify(entity, policy)
	return err
}

// trustedMaterial returns the injected trusted root, or a TUF-fetched root
// cached for trustRootTTL.
func (v *verifier) trustedMaterial(ctx context.Context) (root.TrustedMaterial, error) {
	if v.trustRoot != nil {
		return v.trustRoot, nil
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cachedRoot != nil && time.Since(v.fetchedAt) < trustRootTTL {
		return v.cachedRoot, nil
	}
	tr, err := root.FetchTrustedRootWithOptions(tuf.DefaultOptions().WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("fetch sigstore trusted root: %w", err)
	}
	v.cachedRoot = tr
	v.fetchedAt = time.Now()
	return tr, nil
}

// toBundleProto converts one cosign signature layer into a Sigstore bundle
// protobuf. The key hint is only used for key-based signatures.
func (s SignatureLayer) toBundleProto(keyHint string) (*protobundle.Bundle, error) {
	mediaType, err := bundle.MediaTypeString("0.1")
	if err != nil {
		return nil, err
	}
	payloadDigest := sha256.Sum256(s.Payload)
	pb := &protobundle.Bundle{
		MediaType: mediaType,
		Content: &protobundle.Bundle_MessageSignature{MessageSignature: &protocommon.MessageSignature{
			MessageDigest: &protocommon.HashOutput{
				Algorithm: protocommon.HashAlgorithm_SHA2_256,
				Digest:    payloadDigest[:],
			},
			Signature: s.Signature,
		}},
	}

	if s.Certificate != nil {
		certs := []*protocommon.X509Certificate{{RawBytes: s.Certificate.Raw}}
		for _, c := range s.Chain {
			certs = append(certs, &protocommon.X509Certificate{RawBytes: c.Raw})
		}
		pb.VerificationMaterial = &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_X509CertificateChain{
				X509CertificateChain: &protocommon.X509CertificateChain{Certificates: certs},
			},
		}
	} else {
		if keyHint == "" {
			return nil, errors.New("signature has no certificate and no public key hint")
		}
		pb.VerificationMaterial = &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_PublicKey{
				PublicKey: &protocommon.PublicKeyIdentifier{Hint: keyHint},
			},
		}
	}

	if s.Rekor != nil {
		if len(s.Rekor.SignedEntryTimestamp) == 0 || len(s.Rekor.Body) == 0 || len(s.Rekor.LogID) == 0 {
			return nil, errors.New("incomplete Rekor bundle")
		}
		pb.VerificationMaterial.TlogEntries = []*protorekor.TransparencyLogEntry{{
			LogIndex:    s.Rekor.LogIndex,
			LogId:       &protocommon.LogId{KeyId: s.Rekor.LogID},
			KindVersion: &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.1"},
			// IntegratedTime is only trusted because the inclusion promise
			// below is verified against the log's public key.
			IntegratedTime:    s.Rekor.IntegratedTime,
			InclusionPromise:  &protorekor.InclusionPromise{SignedEntryTimestamp: s.Rekor.SignedEntryTimestamp},
			CanonicalizedBody: s.Rekor.Body,
		}}
	}

	return pb, nil
}
