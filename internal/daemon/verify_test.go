package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/history"
	"github.com/dockhand/dockhand/internal/imageverify"
	"github.com/dockhand/dockhand/internal/metrics"
)

// fakeVerifier records Verify calls and returns a fixed error.
type fakeVerifier struct {
	mu     sync.Mutex
	calls  int
	images []string
	err    error
}

func (f *fakeVerifier) Verify(_ context.Context, imageRef string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.images = append(f.images, imageRef)
	return f.err
}

func (f *fakeVerifier) snapshot() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]string(nil), f.images...)
}

// verifyConfig returns a configuration with signature verification enabled
// and a valid keyless trust policy.
func verifyConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.VerifySignatures = true
	cfg.CosignIdentity = "alice@example.com"
	cfg.CosignIssuer = "https://issuer.example"
	return cfg
}

func TestVerifierDefaultsToNoop(t *testing.T) {
	d := New(config.DefaultConfig(), nil)
	if _, ok := d.verifier.(imageverify.Noop); !ok {
		t.Fatalf("expected the noop verifier when verification is disabled, got %T", d.verifier)
	}
}

func TestSignatureVerificationFailureBlocksUpdate(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())

	var payload map[string]interface{}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &payload)
		w.WriteHeader(http.StatusOK)
	}))
	defer h.Close()

	fc := &fakeClient{pulledID: testNewImage}
	cfg := verifyConfig()
	cfg.GenericWebhookURL = h.URL
	before := metrics.GetSnapshot().UpdatesFailed
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	fv := &fakeVerifier{err: errors.New("no valid signature")}
	d.verifier = fv

	d.RunOnce()

	if fc.recreateCount() != 0 {
		t.Fatalf("verification failure must block recreate, got %d", fc.recreateCount())
	}
	calls, images := fv.snapshot()
	if calls != 1 || len(images) != 1 || images[0] != "nginx:latest" {
		t.Fatalf("expected one verification of nginx:latest, got calls=%d images=%v", calls, images)
	}

	records := readHistory(t)
	if len(records) != 1 {
		t.Fatalf("expected 1 history record, got %d: %+v", len(records), records)
	}
	r := records[0]
	if r.Result != history.Failure {
		t.Fatalf("expected a failure record, got %q", r.Result)
	}
	if !strings.Contains(r.Error, "signature verification failed") {
		t.Fatalf("expected the error to name signature verification, got %q", r.Error)
	}
	if r.Verified == nil || *r.Verified {
		t.Fatalf("expected verified=false in the record, got %v", r.Verified)
	}
	if got := metrics.GetSnapshot().UpdatesFailed; got != before+1 {
		t.Fatalf("expected one failed update metric, got %d -> %d", before, got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := d.notifier.Wait(ctx); err != nil {
		t.Fatalf(waitFailMsg, err)
	}
	if title, ok := payload["title"].(string); !ok || title != "Signature verification failed: c1" {
		t.Fatalf("expected a signature-failure notification, got %v", payload["title"])
	}
}

func TestSignatureVerificationSuccessAllowsUpdate(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())

	fc := &fakeClient{pulledID: testNewImage}
	d := New(verifyConfig(), []Host{{Name: "test", Client: fc}})
	fv := &fakeVerifier{}
	d.verifier = fv

	d.RunOnce()

	if fc.recreateCount() != 1 {
		t.Fatalf("expected the update to proceed, got %d recreates", fc.recreateCount())
	}
	if calls, _ := fv.snapshot(); calls != 1 {
		t.Fatalf("expected one verification, got %d", calls)
	}
	records := readHistory(t)
	if len(records) != 1 || records[0].Result != history.Success {
		t.Fatalf("expected one success record, got %+v", records)
	}
	if records[0].Verified == nil || !*records[0].Verified {
		t.Fatalf("expected verified=true in the record, got %v", records[0].Verified)
	}
}

func TestDryRunSkipsSignatureVerification(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage}
	cfg := verifyConfig()
	cfg.DryRun = true
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	fv := &fakeVerifier{err: errors.New("must not be called in dry-run")}
	d.verifier = fv

	d.RunOnce()

	if calls, _ := fv.snapshot(); calls != 0 {
		t.Fatalf("dry-run must not verify signatures, got %d calls", calls)
	}
	if fc.recreateCount() != 0 {
		t.Fatalf("dry-run must not recreate, got %d", fc.recreateCount())
	}
}

func TestSignatureVerificationFailureBlocksSelfUpdate(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())

	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	d := New(verifyConfig(), localHost(fc))
	enableSelf(t, d, "selfid")
	d.verifier = &fakeVerifier{err: errors.New("no valid signature")}
	exits := 0
	d.exitFunc = func(int) { exits++ }

	d.RunOnce()

	if spawned, _, _, _, _ := fc.workerSnapshot(); spawned {
		t.Fatal("verification failure must not spawn a self-update worker")
	}
	if exits != 0 {
		t.Fatalf("verification failure must not stop the daemon, got %d exits", exits)
	}
	records := readHistory(t)
	if len(records) != 1 || records[0].Result != history.Failure {
		t.Fatalf("expected a failed history record for the self container, got %+v", records)
	}
}

func TestSelfUpdateVerifiesBeforeSpawningWorker(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())

	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{selfContainer()}}
	d := New(verifyConfig(), localHost(fc))
	enableSelf(t, d, "selfid")
	fv := &fakeVerifier{}
	d.verifier = fv
	d.exitFunc = func(int) {}

	d.RunOnce()

	deadline := time.Now().Add(time.Second)
	for {
		if spawned, _, _, _, _ := fc.workerSnapshot(); spawned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expected a self-update worker to be spawned")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if calls, _ := fv.snapshot(); calls != 1 {
		t.Fatalf("expected the image to be verified before spawning the worker, got %d calls", calls)
	}
}

func TestVerifierConstructionErrorFailsClosed(t *testing.T) {
	t.Setenv("DOCKHAND_STATE_DIR", t.TempDir())

	fc := &fakeClient{pulledID: testNewImage}
	cfg := verifyConfig()
	cfg.CosignIdentity = ""
	cfg.CosignIssuer = ""
	cfg.CosignPublicKey = filepath.Join(t.TempDir(), "missing.pub")
	d := New(cfg, []Host{{Name: "test", Client: fc}})

	if _, ok := d.verifier.(failingVerifier); !ok {
		t.Fatalf("expected a failing verifier for a bad configuration, got %T", d.verifier)
	}
	d.RunOnce()

	if fc.recreateCount() != 0 {
		t.Fatalf("a misconfigured verifier must fail closed, got %d recreates", fc.recreateCount())
	}
	records := readHistory(t)
	if len(records) != 1 || records[0].Result != history.Failure {
		t.Fatalf("expected a failed history record, got %+v", records)
	}
}
