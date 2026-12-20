package daemon

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/history"
	"github.com/dockhand/dockhand/internal/notify"
)

func fixedClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func TestPatchWindowTimezoneEvaluation(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.PatchWindow = "02:00-06:00"
	cfg.PatchWindowTimezone = "UTC"

	// 22:00 in UTC-5 is 03:00 UTC: inside the window even though the caller's
	// wall clock says 22:00.
	fc := &fakeClient{pulledID: testNewImage}
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.Now = fixedClock(time.Date(2026, 1, 6, 22, 0, 0, 0, time.FixedZone("UTC-5", -5*3600)))
	d.RunOnce()
	if fc.recreated != 1 {
		t.Fatalf("expected recreate at 03:00 UTC, got %d", fc.recreated)
	}

	// 12:00 in UTC-5 is 17:00 UTC: outside the window.
	fc2 := &fakeClient{pulledID: testNewImage}
	d2 := New(cfg, []Host{{Name: "test", Client: fc2}})
	d2.Now = fixedClock(time.Date(2026, 1, 6, 12, 0, 0, 0, time.FixedZone("UTC-5", -5*3600)))
	d2.RunOnce()
	if fc2.recreated != 0 {
		t.Fatalf("expected no recreate at 17:00 UTC, got %d", fc2.recreated)
	}
}

func TestCronGating(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ScheduleCron = "0 3 * * *" // every day at 03:00
	at := func(h, m int) time.Time {
		return time.Date(2026, 1, 6, h, m, 0, 0, time.Local)
	}

	fc := &fakeClient{pulledID: testNewImage}
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.Now = fixedClock(at(3, 0))
	d.RunOnce()
	if fc.recreated != 1 {
		t.Fatalf("expected recreate when cron matches, got %d", fc.recreated)
	}

	d.Now = fixedClock(at(3, 1))
	d.RunOnce()
	if fc.recreated != 1 {
		t.Fatalf("expected no extra recreate when cron does not match, got %d", fc.recreated)
	}
}

func TestCronAndWindowMustBothAllow(t *testing.T) {
	at := func(h, m int) time.Time {
		return time.Date(2026, 1, 6, h, m, 0, 0, time.Local)
	}

	// Cron matches but the window is closed.
	cfg := config.DefaultConfig()
	cfg.ScheduleCron = "0 3 * * *"
	cfg.PatchWindow = "04:00-05:00"
	fc := &fakeClient{pulledID: testNewImage}
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.Now = fixedClock(at(3, 0))
	d.RunOnce()
	if fc.recreated != 0 {
		t.Fatalf("expected no recreate when the window is closed, got %d", fc.recreated)
	}

	// Window is open but the cron does not match.
	cfg2 := config.DefaultConfig()
	cfg2.ScheduleCron = "0 3 * * *"
	cfg2.PatchWindow = fullDayWindow
	fc2 := &fakeClient{pulledID: testNewImage}
	d2 := New(cfg2, []Host{{Name: "test", Client: fc2}})
	d2.Now = fixedClock(at(3, 1))
	d2.RunOnce()
	if fc2.recreated != 0 {
		t.Fatalf("expected no recreate when cron does not match, got %d", fc2.recreated)
	}
}

func TestPerContainerPatchWindowLabelOverride(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.PatchWindow = "23:00-01:00" // closed at noon
	fc := &fakeClient{pulledID: testNewImage, containers: []docker.Container{
		{
			ID: "labelled", Image: "nginx:latest", ImageID: testOldImage,
			Labels: map[string]string{"dockhand.patch_window": "00:00-23:59"},
			Names:  []string{"/labelled"},
		},
		{
			ID: "plain", Image: "nginx:latest", ImageID: testOldImage,
			Labels: map[string]string{},
			Names:  []string{"/plain"},
		},
		{
			ID: "invalid-label", Image: "nginx:latest", ImageID: testOldImage,
			Labels: map[string]string{"dockhand.patch_window": "not-a-window"},
			Names:  []string{"/invalid-label"},
		},
	}}
	var mu sync.Mutex
	var recreatedIDs []string
	fc.RecreateFunc = func(_ context.Context, c docker.Container, _ string, _ docker.RecreateOptions) error {
		mu.Lock()
		defer mu.Unlock()
		recreatedIDs = append(recreatedIDs, c.ID)
		return nil
	}
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.Now = fixedClock(time.Date(2026, 1, 6, 12, 0, 0, 0, time.Local))
	d.RunOnce()
	if fc.recreated != 1 {
		t.Fatalf("expected only the labelled container to be recreated, got %d", fc.recreated)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(recreatedIDs) != 1 || recreatedIDs[0] != "labelled" {
		t.Fatalf("expected the labelled container to be the target, got %v", recreatedIDs)
	}
}

func TestQuietHoursSuppressesNonFailureNotifications(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.QuietHours = fullDayWindow // quiet all day
	d := New(cfg, nil)
	d.Now = fixedClock(time.Date(2026, 1, 6, 12, 0, 0, 0, time.UTC))

	f := &fakeSvc{}
	d.notifier = notify.NewMultiNotifier()
	d.notifier.SetCooldown(0)
	d.notifier.Add(f)

	d.notify(context.Background(), "success", "S", "ok")
	d.notify(context.Background(), "failure", "F", "err")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := d.notifier.Wait(ctx); err != nil {
		t.Fatalf(waitFailMsg, err)
	}
	if len(f.calls) != 1 || f.calls[0] != "F|err" {
		t.Fatalf("expected only the failure notification during quiet hours, got %v", f.calls)
	}
}

func TestQuietHoursStillWritesUpdateHistory(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = fullDayWindow
	cfg.QuietHours = fullDayWindow // quiet all day
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.Now = fixedClock(time.Date(2026, 1, 6, 12, 0, 0, 0, time.UTC))

	var records []history.Record
	d.historyAppend = func(r history.Record) error {
		records = append(records, r)
		return nil
	}
	f := &fakeSvc{}
	d.notifier = notify.NewMultiNotifier()
	d.notifier.SetCooldown(0)
	d.notifier.Add(f)

	d.RunOnce()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := d.notifier.Wait(ctx); err != nil {
		t.Fatalf(waitFailMsg, err)
	}
	if len(records) != 1 {
		t.Fatalf("expected one history record during quiet hours, got %d", len(records))
	}
	if records[0].Result != history.Success {
		t.Fatalf("expected a success history record, got %+v", records[0])
	}
	if len(f.calls) != 0 {
		t.Fatalf("expected the success notification to be suppressed, got %v", f.calls)
	}
}

func TestReloadAppliesChangedPatchWindow(t *testing.T) {
	fc := &fakeClient{pulledID: testNewImage}
	cfg := config.DefaultConfig()
	cfg.PatchWindow = "23:00-01:00" // closed at noon
	d := New(cfg, []Host{{Name: "test", Client: fc}})
	d.Now = fixedClock(time.Date(2026, 1, 6, 12, 0, 0, 0, time.Local))

	d.RunOnce()
	if fc.recreated != 0 {
		t.Fatalf("expected no recreate before reload, got %d", fc.recreated)
	}

	next := config.DefaultConfig()
	next.PatchWindow = fullDayWindow
	if err := d.Reload(next); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	d.RunOnce()
	if fc.recreated != 1 {
		t.Fatalf("expected recreate after reloading an open window, got %d", fc.recreated)
	}
}

func TestReloadRejectsInvalidSchedule(t *testing.T) {
	d := New(config.DefaultConfig(), nil)
	bad := config.DefaultConfig()
	bad.PatchWindow = "not-a-window"
	if err := d.Reload(bad); err == nil {
		t.Fatal("expected Reload to reject an invalid patch window")
	}
	if got := d.Config().PatchWindow; got != "" {
		t.Fatalf("rejected reload changed the config: %q", got)
	}
}
