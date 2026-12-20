package daemon

import (
	"context"
	"fmt"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/imageverify"
	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/metrics"
)

// buildVerifier constructs the image signature verifier described by cfg.
// Misconfiguration is logged and turned into a verifier that fails closed:
// ValidateValues normally rejects such a config at startup, but a caller that
// bypasses validation must never get unverified updates.
func buildVerifier(cfg *config.Config) imageverify.Verifier {
	v, err := imageverify.New(imageverify.Config{
		Enabled:   cfg.VerifySignatures,
		Identity:  cfg.CosignIdentity,
		Issuer:    cfg.CosignIssuer,
		PublicKey: cfg.CosignPublicKey,
		Timeout:   cfg.VerifyTimeout,
	})
	if err != nil {
		logging.Get().Error().Err(err).Msg("invalid image signature verification configuration; updates will be refused")
		return failingVerifier{err: err}
	}
	return v
}

// failingVerifier refuses every image. It is used when verification is
// enabled but its configuration could not be built.
type failingVerifier struct{ err error }

// Verify always fails.
func (f failingVerifier) Verify(context.Context, string) error {
	return fmt.Errorf("image signature verification is misconfigured: %w", f.err)
}

// verifyTargetImage checks targetImage before it is recreated or a self-update
// worker is spawned. It returns nil when verification is disabled or passed.
// On failure it records a failed history entry, notifies, counts a failed
// update and the caller must not proceed. The returned *bool is the
// verification outcome stored in history (nil when not attempted).
func (d *Daemon) verifyTargetImage(ctx context.Context, c docker.Container, targetImage string) (*bool, error) {
	cfg := d.Config()
	if !cfg.VerifySignatures {
		return nil, nil
	}
	start := d.Now()
	verifier := d.verifier
	if verifier == nil {
		verifier = imageverify.Noop{}
	}
	// Bound the whole verification even if the injected verifier does not
	// apply its own timeout. The timeout context is only used for Verify so
	// the failure notification is not cancelled when verification returns.
	verifyCtx := ctx
	if timeout := cfg.VerifyTimeout; timeout > 0 {
		var cancel context.CancelFunc
		verifyCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := verifier.Verify(verifyCtx, targetImage); err != nil {
		failed := false
		verifyErr := fmt.Errorf("signature verification failed: %w", err)
		logging.Get().Error().Err(err).Str("container", c.ID).Str("image", targetImage).Msg("image signature verification failed; not updating container")
		d.recordHistory(c, c.ImageID, targetImage, start, verifyErr, &failed)
		d.notify(ctx, "failure", fmt.Sprintf("Signature verification failed: %s", c.ID), verifyErr.Error())
		metrics.IncUpdateFailed()
		return &failed, verifyErr
	}
	logging.Get().Info().Str("container", c.ID).Str("image", targetImage).Msg("image signature verified")
	verified := true
	return &verified, nil
}
