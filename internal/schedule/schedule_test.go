package schedule_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/schedule"
)

func mustWindow(t *testing.T, spec, timezone string) schedule.Window {
	t.Helper()
	w, err := schedule.ParseWindow(spec, timezone)
	if err != nil {
		t.Fatalf("ParseWindow(%q, %q): %v", spec, timezone, err)
	}
	return w
}

func mustCron(t *testing.T, spec string) schedule.Cron {
	t.Helper()
	c, err := schedule.ParseCron(spec)
	if err != nil {
		t.Fatalf("ParseCron(%q): %v", spec, err)
	}
	return c
}

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("timezone %s unavailable: %v", name, err)
	}
	return loc
}

func TestParseWindow(t *testing.T) {
	tests := []struct {
		name     string
		spec     string
		timezone string
		wantErr  bool
	}{
		{"empty spec", "", "", false},
		{"normal", "02:00-06:00", "", false},
		{"crosses midnight", "23:00-02:00", "", false},
		{"equal bounds", "10:00-10:00", "", false},
		{"full day", "00:00-23:59", "", false},
		{"explicit utc", "02:00-06:00", "UTC", false},
		{"invalid text", "not-a-window", "", true},
		{"garbage suffix", "10:00-12:00garbage", "", true},
		{"unpadded hour", "1:00-2:00", "", true},
		{"unpadded end", "01:00-2:00", "", true},
		{"hour out of range", "25:00-26:00", "", true},
		{"minute out of range", "10:60-12:00", "", true},
		{"missing end", "10:00", "", true},
		{"missing start", "-10:00", "", true},
		{"missing end after dash", "10:00-", "", true},
		{"spaces around dash", "10:00 - 12:00", "", true},
		{"wrong separator", "10:00_12:00", "", true},
		{"non numeric", "aa:bb-cc:dd", "", true},
		{"too short", "10:00-12:0", "", true},
		{"too long", "10:00-12:000", "", true},
		{"invalid timezone", "02:00-06:00", "Mars/Olympus", true},
		{"invalid timezone with empty spec", "", "Mars/Olympus", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := schedule.ParseWindow(tc.spec, tc.timezone)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseWindow(%q, %q) error = %v, wantErr %v", tc.spec, tc.timezone, err, tc.wantErr)
			}
		})
	}
}

func TestWindowWithin(t *testing.T) {
	at := func(h, m int) time.Time {
		return time.Date(2026, 6, 15, h, m, 0, 0, time.UTC)
	}
	tests := []struct {
		name string
		spec string
		now  time.Time
		want bool
	}{
		{"inside", "02:00-06:00", at(3, 30), true},
		{"before", "02:00-06:00", at(1, 59), false},
		{"start inclusive", "02:00-06:00", at(2, 0), true},
		{"end inclusive", "02:00-06:00", at(6, 0), true},
		{"end inclusive with seconds", "02:00-06:00", time.Date(2026, 6, 15, 6, 0, 59, 0, time.UTC), true},
		{"after", "02:00-06:00", at(6, 1), false},
		{"wrap before midnight", "23:00-02:00", at(23, 30), true},
		{"wrap after midnight", "23:00-02:00", at(0, 30), true},
		{"wrap end inclusive", "23:00-02:00", at(2, 0), true},
		{"wrap just after end", "23:00-02:00", at(2, 1), false},
		{"wrap outside", "23:00-02:00", at(12, 0), false},
		{"wrap start inclusive", "23:00-02:00", at(23, 0), true},
		{"wrap just before start", "23:00-02:00", at(22, 59), false},
		{"equal bounds is all day", "10:00-10:00", at(4, 0), true},
		{"empty spec is always open", "", at(4, 0), true},
		{"full day first minute", "00:00-23:59", at(0, 0), true},
		{"full day last minute", "00:00-23:59", at(23, 59), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := mustWindow(t, tc.spec, "UTC")
			got, err := w.Within(tc.now)
			if err != nil {
				t.Fatalf("Within(%s): %v", tc.now, err)
			}
			if got != tc.want {
				t.Fatalf("Within(%q, %s) = %v, want %v", tc.spec, tc.now, got, tc.want)
			}
		})
	}
}

func TestWindowWithinTimezone(t *testing.T) {
	ny := mustLocation(t, "America/New_York")
	tokyo := mustLocation(t, "Asia/Tokyo")
	tests := []struct {
		name string
		spec string
		tz   string
		now  time.Time
		want bool
	}{
		{"new york morning", "09:00-17:00", ny.String(), time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC), true},  // 09:00 EDT
		{"new york evening", "09:00-17:00", ny.String(), time.Date(2026, 6, 1, 22, 0, 0, 0, time.UTC), false}, // 18:00 EDT
		{"new york winter", "09:00-17:00", ny.String(), time.Date(2026, 1, 15, 14, 30, 0, 0, time.UTC), true}, // 09:30 EST
		{"tokyo morning", "09:00-17:00", tokyo.String(), time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC), true},   // 10:00 JST
		{"tokyo wrap", "23:00-02:00", tokyo.String(), time.Date(2026, 6, 1, 16, 0, 0, 0, time.UTC), true},     // 01:00 JST next day
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := mustWindow(t, tc.spec, tc.tz)
			got, err := w.Within(tc.now)
			if err != nil {
				t.Fatalf("Within(%s): %v", tc.now, err)
			}
			if got != tc.want {
				t.Fatalf("Within(%q in %s, %s) = %v, want %v", tc.spec, tc.tz, tc.now, got, tc.want)
			}
		})
	}
}

func TestWindowWithinIgnoresCallerLocation(t *testing.T) {
	ny := mustLocation(t, "America/New_York")
	w := mustWindow(t, "09:00-17:00", ny.String())
	instant := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC) // 09:00 EDT
	for _, now := range []time.Time{
		instant,
		instant.In(ny),
		instant.In(time.FixedZone("elsewhere", 3600)),
	} {
		got, err := w.Within(now)
		if err != nil {
			t.Fatalf("Within(%s): %v", now, err)
		}
		if !got {
			t.Fatalf("Within(%s) = false, want true", now)
		}
	}
}

func TestWindowWithinDST(t *testing.T) {
	ny := mustLocation(t, "America/New_York")
	tests := []struct {
		name string
		spec string
		now  time.Time
		want bool
	}{
		// 2026-03-08: 02:00 EST jumps to 03:00 EDT.
		{"before spring forward", "01:00-02:00", time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC), true}, // 01:30 EST
		{"after spring forward", "01:00-02:00", time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC), false}, // 03:30 EDT
		{"new wall clock", "03:00-04:00", time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC), true},        // 03:30 EDT
		// 2026-11-01: 01:30 occurs twice, once in each offset.
		{"first 01:30", "01:00-02:00", time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC), true},  // 01:30 EDT
		{"second 01:30", "01:00-02:00", time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC), true}, // 01:30 EST
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := mustWindow(t, tc.spec, ny.String())
			got, err := w.Within(tc.now)
			if err != nil {
				t.Fatalf("Within(%s): %v", tc.now, err)
			}
			if got != tc.want {
				t.Fatalf("Within(%q, %s) = %v, want %v", tc.spec, tc.now, got, tc.want)
			}
		})
	}
}

func TestWindowUsesLocalTimezoneByDefault(t *testing.T) {
	w := mustWindow(t, "09:00-10:00", "")
	inside := time.Date(2026, 6, 15, 9, 30, 0, 0, time.Local)
	got, err := w.Within(inside)
	if err != nil {
		t.Fatalf("Within(%s): %v", inside, err)
	}
	if !got {
		t.Fatalf("Within(%s) = false, want true in local timezone", inside)
	}
}

func TestWindowZeroValue(t *testing.T) {
	var w schedule.Window
	if _, err := w.Within(time.Now()); err == nil {
		t.Fatal("zero Window should report an error")
	}
}

func TestParseCronInvalid(t *testing.T) {
	tests := []struct {
		name string
		spec string
	}{
		{"empty", ""},
		{"too few fields", "* * * *"},
		{"too many fields", "* * * * * *"},
		{"minute out of range", "60 * * * *"},
		{"hour out of range", "* 24 * * *"},
		{"day of month zero", "* * 0 * *"},
		{"day of month out of range", "* * 32 * *"},
		{"month zero", "* * * 0 *"},
		{"month out of range", "* * * 13 *"},
		{"day of week out of range", "* * * * 7"},
		{"zero step", "*/0 * * * *"},
		{"invalid step", "*/x * * * *"},
		{"empty step", "5/ * * * *"},
		{"double step", "1/2/3 * * * *"},
		{"reversed range", "1-0 * * * *"},
		{"range out of range", "1-60 * * * *"},
		{"letters", "a * * * *"},
		{"weekday name", "* * * * MON"},
		{"question mark", "? * * * *"},
		{"double comma", "1,,2 * * * *"},
		{"leading comma", ",1 * * * *"},
		{"trailing comma", "1, * * * *"},
		{"open range", "1- * * * *"},
		{"negative", "-1 * * * *"},
		{"double dash", "1-2-3 * * * *"},
		{"decimal", "1.5 * * * *"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := schedule.ParseCron(tc.spec); err == nil {
				t.Fatalf("ParseCron(%q) = nil error, want error", tc.spec)
			}
		})
	}
}

func TestCronMatches(t *testing.T) {
	at := func(y int, mo time.Month, d, h, m int) time.Time {
		return time.Date(y, mo, d, h, m, 0, 0, time.UTC)
	}
	tests := []struct {
		name string
		spec string
		now  time.Time
		want bool
	}{
		{"every minute", "* * * * *", at(2026, 5, 6, 7, 8), true},
		{"step on", "*/15 * * * *", at(2026, 5, 6, 7, 15), true},
		{"step off", "*/15 * * * *", at(2026, 5, 6, 7, 7), false},
		{"list hit", "1,2 * * * *", at(2026, 5, 6, 7, 2), true},
		{"list miss", "1,2 * * * *", at(2026, 5, 6, 7, 3), false},
		{"range hit", "1-5 * * * *", at(2026, 5, 6, 7, 5), true},
		{"range miss", "1-5 * * * *", at(2026, 5, 6, 7, 6), false},
		{"range with step hit", "0-30/10 * * * *", at(2026, 5, 6, 7, 20), true},
		{"range with step miss", "0-30/10 * * * *", at(2026, 5, 6, 7, 25), false},
		{"single with step hit", "5/15 * * * *", at(2026, 5, 6, 7, 35), true},
		{"single with step miss", "5/15 * * * *", at(2026, 5, 6, 7, 36), false},
		{"business hours", "0 9-17 * * 1-5", at(2026, 5, 6, 10, 0), true},
		{"business hours evening", "0 9-17 * * 1-5", at(2026, 5, 6, 18, 0), false},
		{"business hours weekend", "0 9-17 * * 1-5", at(2026, 5, 9, 10, 0), false},
		{"month hit", "0 0 1 2 *", at(2026, 2, 1, 0, 0), true},
		{"month miss", "0 0 1 2 *", at(2026, 3, 1, 0, 0), false},
		{"day of month", "0 0 13 * *", at(2026, 5, 13, 0, 0), true},
		{"sunday", "0 0 * * 0", at(2026, 5, 10, 0, 0), true},
		{"not sunday", "0 0 * * 0", at(2026, 5, 11, 0, 0), false},
		{"seconds ignored", "0 0 * * *", time.Date(2026, 5, 6, 0, 0, 45, 0, time.UTC), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := mustCron(t, tc.spec)
			if got := c.Matches(tc.now); got != tc.want {
				t.Fatalf("Matches(%q, %s) = %v, want %v", tc.spec, tc.now, got, tc.want)
			}
		})
	}
}

func TestCronDayFieldsUseOrSemantics(t *testing.T) {
	c := mustCron(t, "0 0 13 * 5")
	tests := []struct {
		name string
		now  time.Time
		want bool
	}{
		// 2026-04-13 is a Monday, matched by day-of-month.
		{"thirteenth", time.Date(2026, 4, 13, 0, 0, 0, 0, time.UTC), true},
		// 2026-03-20 is a Friday but not the 13th, matched by day-of-week.
		{"friday", time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC), true},
		// 2026-03-16 is a Monday and not the 13th.
		{"neither", time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := c.Matches(tc.now); got != tc.want {
				t.Fatalf("Matches(%s) = %v, want %v", tc.now, got, tc.want)
			}
		})
	}
}

func TestCronNext(t *testing.T) {
	at := func(y int, mo time.Month, d, h, m, s int) time.Time {
		return time.Date(y, mo, d, h, m, s, 0, time.UTC)
	}
	tests := []struct {
		name string
		spec string
		from time.Time
		want time.Time
		ok   bool
	}{
		{"next quarter hour", "*/15 * * * *", at(2026, 5, 6, 10, 7, 30), at(2026, 5, 6, 10, 15, 0), true},
		{"strictly after a match", "*/15 * * * *", at(2026, 5, 6, 10, 15, 0), at(2026, 5, 6, 10, 30, 0), true},
		{"next midnight", "0 0 * * *", at(2026, 5, 6, 10, 0, 0), at(2026, 5, 7, 0, 0, 0), true},
		{"next year", "0 0 1 1 *", at(2026, 1, 1, 0, 0, 0), at(2027, 1, 1, 0, 0, 0), true},
		{"later today", "30 2 * * *", at(2026, 5, 6, 1, 0, 0), at(2026, 5, 6, 2, 30, 0), true},
		{"leap day beyond bound", "0 0 29 2 *", at(2026, 3, 1, 0, 0, 0), time.Time{}, false},
		{"impossible date", "0 0 31 2 *", at(2026, 1, 1, 0, 0, 0), time.Time{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := mustCron(t, tc.spec)
			got, ok := c.Next(tc.from)
			if ok != tc.ok {
				t.Fatalf("Next(%q, %s) ok = %v, want %v", tc.spec, tc.from, ok, tc.ok)
			}
			if !tc.want.Equal(got) {
				t.Fatalf("Next(%q, %s) = %s, want %s", tc.spec, tc.from, got, tc.want)
			}
		})
	}
}

func TestCronNextAcrossDST(t *testing.T) {
	ny := mustLocation(t, "America/New_York")
	c := mustCron(t, "30 2 * * *")
	from := time.Date(2026, 3, 8, 0, 0, 0, 0, ny)
	got, ok := c.Next(from)
	// 02:30 does not exist on 2026-03-08 in New York, so the next run is the
	// following day.
	want := time.Date(2026, 3, 9, 2, 30, 0, 0, ny)
	if !ok {
		t.Fatalf("Next(%q, %s) found no match", "30 2 * * *", from)
	}
	if !got.Equal(want) {
		t.Fatalf("Next(%q, %s) = %s, want %s", "30 2 * * *", from, got, want)
	}
}

func TestCronZeroValue(t *testing.T) {
	var c schedule.Cron
	if c.Matches(time.Now()) {
		t.Fatal("zero Cron should match nothing")
	}
	if _, ok := c.Next(time.Now()); ok {
		t.Fatal("zero Cron should have no next time")
	}
}

func TestParseQuietHours(t *testing.T) {
	tests := []struct {
		name    string
		spec    string
		tz      string
		wantErr bool
	}{
		{"empty disables", "", "", false},
		{"valid", "22:00-07:00", "UTC", false},
		{"crosses midnight", "23:00-01:00", "", false},
		{"invalid spec", "nope", "", true},
		{"invalid timezone", "22:00-07:00", "Mars/Olympus", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := schedule.ParseQuietHours(tc.spec, tc.tz)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseQuietHours(%q, %q) error = %v, wantErr %v", tc.spec, tc.tz, err, tc.wantErr)
			}
		})
	}
}

func TestInQuietHours(t *testing.T) {
	at := func(h, m int) time.Time {
		return time.Date(2026, 5, 6, h, m, 0, 0, time.UTC)
	}
	tests := []struct {
		name string
		spec string
		now  time.Time
		want bool
	}{
		{"empty never quiet", "", at(23, 0), false},
		{"inside wrap", "22:00-07:00", at(23, 0), true},
		{"after midnight", "22:00-07:00", at(6, 59), true},
		{"end inclusive", "22:00-07:00", at(7, 0), true},
		{"outside wrap", "22:00-07:00", at(12, 0), false},
		{"inside normal", "09:00-17:00", at(12, 0), true},
		{"outside normal", "09:00-17:00", at(18, 0), false},
		{"equal bounds is all day", "00:00-00:00", at(15, 0), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q, err := schedule.ParseQuietHours(tc.spec, "UTC")
			if err != nil {
				t.Fatalf("ParseQuietHours(%q): %v", tc.spec, err)
			}
			if got := q.InQuietHours(tc.now); got != tc.want {
				t.Fatalf("InQuietHours(%q, %s) = %v, want %v", tc.spec, tc.now, got, tc.want)
			}
		})
	}
}

func TestQuietHoursTimezone(t *testing.T) {
	ny := mustLocation(t, "America/New_York")
	q, err := schedule.ParseQuietHours("22:00-07:00", ny.String())
	if err != nil {
		t.Fatalf("ParseQuietHours: %v", err)
	}
	// 2026-06-02 03:00 UTC is 2026-06-01 23:00 EDT.
	if !q.InQuietHours(time.Date(2026, 6, 2, 3, 0, 0, 0, time.UTC)) {
		t.Fatal("expected 23:00 EDT to be quiet")
	}
	// 2026-06-01 15:00 UTC is 11:00 EDT.
	if q.InQuietHours(time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC)) {
		t.Fatal("expected 11:00 EDT not to be quiet")
	}
}

func TestQuietHoursZeroValue(t *testing.T) {
	var q schedule.QuietHours
	if q.InQuietHours(time.Now()) {
		t.Fatal("zero QuietHours should never be quiet")
	}
}

func TestPolicyAllowed(t *testing.T) {
	at := func(h, m int) time.Time {
		return time.Date(2026, 5, 6, h, m, 0, 0, time.UTC)
	}
	tests := []struct {
		name        string
		global      string
		containers  map[string]string
		labelKey    string
		now         time.Time
		container   string
		labels      map[string]string
		wantAllowed bool
		wantReason  []string
	}{
		{
			name: "global inside", global: "02:00-06:00", now: at(3, 0),
			wantAllowed: true, wantReason: []string{"inside global window", "02:00-06:00"},
		},
		{
			name: "global outside", global: "02:00-06:00", now: at(7, 0),
			wantAllowed: false, wantReason: []string{"outside global window", "02:00-06:00"},
		},
		{
			name: "empty global is unrestricted", global: "", now: at(7, 0),
			wantAllowed: true, wantReason: []string{"no global window restriction"},
		},
		{
			name: "container override allows", global: "02:00-06:00",
			containers: map[string]string{"web": "10:00-12:00"}, now: at(11, 0), container: "web",
			wantAllowed: true, wantReason: []string{`container "web"`, "10:00-12:00"},
		},
		{
			name: "container override denies", global: "02:00-06:00",
			containers: map[string]string{"web": "10:00-12:00"}, now: at(3, 0), container: "web",
			wantAllowed: false, wantReason: []string{`container "web"`, "10:00-12:00"},
		},
		{
			name: "container override crosses midnight", global: "02:00-06:00",
			containers: map[string]string{"web": "23:00-01:00"}, now: at(0, 30), container: "web",
			wantAllowed: true, wantReason: []string{`container "web"`},
		},
		{
			name: "container override equal bounds", global: "02:00-06:00",
			containers: map[string]string{"web": "08:00-08:00"}, now: at(20, 0), container: "web",
			wantAllowed: true, wantReason: []string{`container "web"`},
		},
		{
			name: "other container uses global", global: "02:00-06:00",
			containers: map[string]string{"web": "10:00-12:00"}, now: at(3, 0), container: "db",
			wantAllowed: true, wantReason: []string{"inside global window"},
		},
		{
			name: "label beats container", global: "02:00-06:00",
			containers: map[string]string{"web": "02:00-04:00"},
			now:        at(11, 0), container: "web",
			labels:      map[string]string{schedule.DefaultPatchWindowLabel: "10:00-12:00"},
			wantAllowed: true, wantReason: []string{`label "dockhand.patch_window"`, "10:00-12:00"},
		},
		{
			name: "custom label key", global: "02:00-06:00", labelKey: "custom.window",
			now: at(11, 0), labels: map[string]string{"custom.window": "10:00-12:00"},
			wantAllowed: true, wantReason: []string{`label "custom.window"`},
		},
		{
			name: "empty label falls through to container", global: "02:00-06:00",
			containers: map[string]string{"web": "10:00-12:00"}, now: at(11, 0), container: "web",
			labels:      map[string]string{schedule.DefaultPatchWindowLabel: ""},
			wantAllowed: true, wantReason: []string{`container "web"`},
		},
		{
			name: "invalid container override falls back to allowed global", global: "02:00-06:00",
			containers: map[string]string{"web": "bogus"}, now: at(3, 0), container: "web",
			wantAllowed: true,
			wantReason:  []string{"invalid override", `container "web"`, "using global window", "inside global window"},
		},
		{
			name: "invalid container override falls back to denied global", global: "02:00-06:00",
			containers: map[string]string{"web": "bogus"}, now: at(7, 0), container: "web",
			wantAllowed: false,
			wantReason:  []string{"invalid override", `container "web"`, "using global window", "outside global window"},
		},
		{
			name: "invalid label override falls back to global", global: "02:00-06:00",
			now: at(3, 0), labels: map[string]string{schedule.DefaultPatchWindowLabel: "nope"},
			wantAllowed: true,
			wantReason:  []string{"invalid override", `label "dockhand.patch_window"`, "using global window"},
		},
		{
			name: "unknown container uses global", global: "02:00-06:00",
			now: at(3, 0), container: "ghost",
			wantAllowed: true, wantReason: []string{"inside global window"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := schedule.Policy{
				Global:     mustWindow(t, tc.global, "UTC"),
				Containers: tc.containers,
				LabelKey:   tc.labelKey,
			}
			allowed, reason := policy.Allowed(tc.now, tc.container, tc.labels)
			if allowed != tc.wantAllowed {
				t.Fatalf("Allowed(%s, %q, %v) allowed = %v (%s), want %v", tc.now, tc.container, tc.labels, allowed, reason, tc.wantAllowed)
			}
			for _, want := range tc.wantReason {
				if !strings.Contains(reason, want) {
					t.Fatalf("Allowed(%s, %q, %v) reason = %q, want it to contain %q", tc.now, tc.container, tc.labels, reason, want)
				}
			}
		})
	}
}

func TestPolicyOverrideInheritsGlobalTimezone(t *testing.T) {
	ny := mustLocation(t, "America/New_York")
	policy := schedule.Policy{
		Global:     mustWindow(t, "02:00-06:00", ny.String()),
		Containers: map[string]string{"web": "09:00-10:00"},
	}
	// 2026-01-15 14:30 UTC is 09:30 EST.
	allowed, reason := policy.Allowed(time.Date(2026, 1, 15, 14, 30, 0, 0, time.UTC), "web", nil)
	if !allowed {
		t.Fatalf("Allowed = false (%s), want true", reason)
	}
}

func TestPolicyZeroValue(t *testing.T) {
	var policy schedule.Policy
	allowed, reason := policy.Allowed(time.Now(), "web", nil)
	if allowed {
		t.Fatal("zero Policy should not allow patching")
	}
	if !strings.Contains(reason, "no global window configured") {
		t.Fatalf("reason = %q, want mention of missing global window", reason)
	}
}

func TestFromConfig(t *testing.T) {
	cfg := schedule.Config{
		PatchWindow:         "02:00-06:00",
		PatchWindowTimezone: "UTC",
		ContainerWindows:    map[string]string{"web": "10:00-12:00"},
		PatchWindowLabel:    "custom.window",
		QuietHours:          "22:00-07:00",
		QuietHoursTimezone:  "UTC",
		Cron:                "*/15 * * * *",
	}
	s, err := schedule.FromConfig(cfg)
	if err != nil {
		t.Fatalf("FromConfig: %v", err)
	}
	if s.Policy.LabelKey != "custom.window" {
		t.Fatalf("LabelKey = %q, want custom.window", s.Policy.LabelKey)
	}
	if allowed, reason := s.Policy.Allowed(time.Date(2026, 5, 6, 3, 0, 0, 0, time.UTC), "", nil); !allowed {
		t.Fatalf("global window should allow 03:00: %s", reason)
	}
	if allowed, reason := s.Policy.Allowed(time.Date(2026, 5, 6, 11, 0, 0, 0, time.UTC), "web", nil); !allowed {
		t.Fatalf("container override should allow 11:00: %s", reason)
	}
	if !s.QuietHours.InQuietHours(time.Date(2026, 5, 6, 23, 0, 0, 0, time.UTC)) {
		t.Fatal("23:00 should be quiet")
	}
	if s.Cron == nil {
		t.Fatal("Cron should be set")
	}
	if !s.Cron.Matches(time.Date(2026, 5, 6, 3, 15, 0, 0, time.UTC)) {
		t.Fatal("03:15 should match */15")
	}
}

func TestFromConfigEmpty(t *testing.T) {
	s, err := schedule.FromConfig(schedule.Config{})
	if err != nil {
		t.Fatalf("FromConfig: %v", err)
	}
	if s.Cron != nil {
		t.Fatal("Cron should be nil when not configured")
	}
	now := time.Date(2026, 5, 6, 12, 0, 0, 0, time.UTC)
	if allowed, reason := s.Policy.Allowed(now, "", nil); !allowed {
		t.Fatalf("empty config should allow patching: %s", reason)
	}
	if s.QuietHours.InQuietHours(now) {
		t.Fatal("empty config should not have quiet hours")
	}
}

func TestFromConfigErrors(t *testing.T) {
	tests := []struct {
		name string
		cfg  schedule.Config
		want string
	}{
		{"invalid patch window", schedule.Config{PatchWindow: "nope"}, "patch window"},
		{"invalid patch timezone", schedule.Config{PatchWindowTimezone: "Mars/Olympus"}, "patch window"},
		{"invalid quiet hours", schedule.Config{QuietHours: "nope"}, "quiet hours"},
		{"invalid quiet timezone", schedule.Config{QuietHours: "22:00-07:00", QuietHoursTimezone: "Mars/Olympus"}, "quiet hours"},
		{"invalid cron", schedule.Config{Cron: "not cron"}, "cron"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := schedule.FromConfig(tc.cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("FromConfig error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestFromConfigKeepsInvalidContainerOverride(t *testing.T) {
	s, err := schedule.FromConfig(schedule.Config{
		PatchWindow:         "02:00-06:00",
		PatchWindowTimezone: "UTC",
		ContainerWindows:    map[string]string{"web": "bogus"},
	})
	if err != nil {
		t.Fatalf("FromConfig should not reject a per-container override: %v", err)
	}
	allowed, reason := s.Policy.Allowed(time.Date(2026, 5, 6, 3, 0, 0, 0, time.UTC), "web", nil)
	if !allowed {
		t.Fatalf("Allowed = false (%s), want fallback to allowing global window", reason)
	}
	if !strings.Contains(reason, "invalid override") {
		t.Fatalf("reason = %q, want it to report the invalid override", reason)
	}
}

func TestConcurrentUse(t *testing.T) {
	w := mustWindow(t, "02:00-06:00", "UTC")
	c := mustCron(t, "*/5 * * * *")
	q, err := schedule.ParseQuietHours("22:00-07:00", "UTC")
	if err != nil {
		t.Fatalf("ParseQuietHours: %v", err)
	}
	p := schedule.Policy{
		Global:     w,
		Containers: map[string]string{"web": "01:00-02:00"},
	}
	now := time.Date(2026, 5, 6, 10, 2, 0, 0, time.UTC)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if _, err := w.Within(now); err != nil {
					t.Errorf("Within: %v", err)
				}
				c.Matches(now)
				if _, ok := c.Next(now); !ok {
					t.Error("Next found no match")
				}
				p.Allowed(now, "web", map[string]string{schedule.DefaultPatchWindowLabel: "03:00-04:00"})
				q.InQuietHours(now)
			}
		}()
	}
	wg.Wait()
}
