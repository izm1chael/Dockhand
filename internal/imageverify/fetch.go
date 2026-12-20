package imageverify

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/opencontainers/go-digest"
)

// Cosign signature layer annotations.
const (
	annotationSignature   = "dev.cosignproject.cosign/signature"
	annotationCertificate = "dev.sigstore.cosign/certificate"
	annotationChain       = "dev.sigstore.cosign/chain"
	annotationBundle      = "dev.sigstore.cosign/bundle"
)

// maxSignatureLayerSize caps how much of a signature layer is read, guarding
// against a malicious registry serving an enormous payload.
const maxSignatureLayerSize = 10 << 20

// SignatureFetcher retrieves the cosign signature artifact stored in a
// registry for an image reference.
type SignatureFetcher interface {
	// Fetch resolves imageRef to a digest and returns its signatures.
	Fetch(ctx context.Context, imageRef string) (*SignatureArtifact, error)
}

// SignatureArtifact is the cosign signature artifact for one image: the digest
// of the signed image plus one entry per signature layer.
type SignatureArtifact struct {
	// Digest is the manifest digest of the signed image.
	Digest digest.Digest
	// Signatures are the individual signatures attached to the image.
	Signatures []SignatureLayer
}

// SignatureLayer is a single cosign signature: the signed payload, the
// signature over it, and the optional verification material stored alongside
// it.
type SignatureLayer struct {
	// Payload is the cosign simple signing JSON payload.
	Payload []byte
	// Signature is the raw signature over Payload.
	Signature []byte
	// Certificate is the leaf Fulcio certificate for keyless signatures.
	Certificate *x509.Certificate
	// Chain holds intermediate certificates for Certificate.
	Chain []*x509.Certificate
	// Rekor is the transparency log entry for the signature, when present.
	Rekor *RekorBundle
}

// RekorBundle is the Rekor transparency log entry stored with a legacy cosign
// signature.
type RekorBundle struct {
	// SignedEntryTimestamp is Rekor's signature over the entry metadata.
	SignedEntryTimestamp []byte
	// Body is the canonicalized Rekor entry body.
	Body []byte
	// IntegratedTime is the Unix time at which Rekor integrated the entry.
	IntegratedTime int64
	// LogIndex is the entry's index in the Rekor log.
	LogIndex int64
	// LogID is the log's public key identifier.
	LogID []byte
}

// registryFetcher fetches cosign signature artifacts with
// go-containerregistry.
type registryFetcher struct {
	remoteOptions []remote.Option
}

func newRegistryFetcher() *registryFetcher {
	return &registryFetcher{remoteOptions: []remote.Option{
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
	}}
}

// Fetch resolves imageRef and reads the signature artifact stored under the
// cosign tag sha256-<digest>.sig in the same repository.
func (f *registryFetcher) Fetch(ctx context.Context, imageRef string) (*SignatureArtifact, error) {
	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return nil, fmt.Errorf("parse image reference %q: %w", imageRef, err)
	}
	opts := append(slices.Clone(f.remoteOptions), remote.WithContext(ctx))

	desc, err := remote.Get(ref, opts...)
	if err != nil {
		return nil, fmt.Errorf("resolve image: %w", err)
	}
	imageDigest := digest.Digest(desc.Digest.String())

	sigRef, err := name.NewTag(ref.Context().Name() + ":" + signatureTag(imageDigest))
	if err != nil {
		return nil, fmt.Errorf("build signature reference: %w", err)
	}
	sigImage, err := remote.Image(sigRef, opts...)
	if err != nil {
		return nil, fmt.Errorf("fetch signature artifact %s: %w", sigRef, err)
	}
	manifest, err := sigImage.Manifest()
	if err != nil {
		return nil, fmt.Errorf("read signature manifest: %w", err)
	}
	layers, err := sigImage.Layers()
	if err != nil {
		return nil, fmt.Errorf("read signature layers: %w", err)
	}
	byDigest := make(map[v1.Hash]v1.Layer, len(layers))
	for _, layer := range layers {
		d, err := layer.Digest()
		if err != nil {
			return nil, fmt.Errorf("read signature layer digest: %w", err)
		}
		byDigest[d] = layer
	}

	artifact := &SignatureArtifact{Digest: imageDigest}
	for _, layerDesc := range manifest.Layers {
		layer, ok := byDigest[layerDesc.Digest]
		if !ok {
			continue
		}
		payload, err := readLayer(layer)
		if err != nil {
			return nil, fmt.Errorf("read signature layer %s: %w", layerDesc.Digest, err)
		}
		sig, err := parseSignatureLayer(payload, layerDesc.Annotations)
		if err != nil {
			return nil, fmt.Errorf("parse signature layer %s: %w", layerDesc.Digest, err)
		}
		if sig == nil {
			continue
		}
		artifact.Signatures = append(artifact.Signatures, *sig)
	}
	if len(artifact.Signatures) == 0 {
		return nil, fmt.Errorf("signature artifact %s has no signatures", sigRef)
	}
	return artifact, nil
}

// signatureTag returns the cosign tag name for an image digest.
func signatureTag(d digest.Digest) string {
	return strings.Replace(d.String(), ":", "-", 1) + ".sig"
}

func readLayer(layer v1.Layer) ([]byte, error) {
	rc, err := layer.Uncompressed()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(io.LimitReader(rc, maxSignatureLayerSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxSignatureLayerSize {
		return nil, errors.New("signature layer exceeds size limit")
	}
	return b, nil
}

// parseSignatureLayer extracts a signature from a cosign layer payload and its
// annotations. It returns nil, nil for layers that carry no signature.
func parseSignatureLayer(payload []byte, annotations map[string]string) (*SignatureLayer, error) {
	sigB64 := annotations[annotationSignature]
	if sigB64 == "" {
		return nil, nil
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return nil, fmt.Errorf("decode signature: %w", err)
	}
	layer := &SignatureLayer{Payload: payload, Signature: sig}

	if certPEM := annotations[annotationCertificate]; certPEM != "" {
		certs, err := parseCertificates([]byte(certPEM))
		if err != nil {
			return nil, fmt.Errorf("parse certificate: %w", err)
		}
		if len(certs) == 0 {
			return nil, errors.New("certificate annotation holds no certificate")
		}
		layer.Certificate = certs[0]
	}
	if chainPEM := annotations[annotationChain]; chainPEM != "" {
		chain, err := parseCertificates([]byte(chainPEM))
		if err != nil {
			return nil, fmt.Errorf("parse certificate chain: %w", err)
		}
		layer.Chain = chain
	}
	if bundleJSON := annotations[annotationBundle]; bundleJSON != "" {
		rb, err := parseRekorBundle([]byte(bundleJSON))
		if err != nil {
			return nil, fmt.Errorf("parse Rekor bundle: %w", err)
		}
		layer.Rekor = rb
	}
	return layer, nil
}

func parseCertificates(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, cert)
	}
	return certs, nil
}

// rekorBundleJSON mirrors the legacy cosign bundle annotation.
type rekorBundleJSON struct {
	SignedEntryTimestamp string `json:"SignedEntryTimestamp"`
	Payload              struct {
		Body           string `json:"body"`
		IntegratedTime int64  `json:"integratedTime"`
		LogIndex       int64  `json:"logIndex"`
		LogID          string `json:"logID"`
	} `json:"Payload"`
}

func parseRekorBundle(data []byte) (*RekorBundle, error) {
	var raw rekorBundleJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	set, err := base64.StdEncoding.DecodeString(raw.SignedEntryTimestamp)
	if err != nil {
		return nil, fmt.Errorf("decode signed entry timestamp: %w", err)
	}
	body, err := base64.StdEncoding.DecodeString(raw.Payload.Body)
	if err != nil {
		return nil, fmt.Errorf("decode entry body: %w", err)
	}
	logID, err := hex.DecodeString(raw.Payload.LogID)
	if err != nil {
		return nil, fmt.Errorf("decode log ID: %w", err)
	}
	return &RekorBundle{
		SignedEntryTimestamp: set,
		Body:                 body,
		IntegratedTime:       raw.Payload.IntegratedTime,
		LogIndex:             raw.Payload.LogIndex,
		LogID:                logID,
	}, nil
}
