// Package schedule provides Dockhand's scheduling primitives: daily time
// windows, five-field cron expressions, per-container window policies and
// notification quiet hours. It uses only the standard library so the daemon
// can map its own configuration onto it without import cycles.
package schedule

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DefaultPatchWindowLabel is the container label consulted for per-container
// patch window overrides when Policy.LabelKey is empty.
const DefaultPatchWindowLabel = "dockhand.patch_window"

// Window is a parsed daily time window in the form "HH:MM-HH:MM", evaluated
// in an optional IANA timezone. A window whose start and end are equal covers
// the whole day, and a window whose end is before its start crosses midnight.
// Both endpoints are inclusive at minute resolution, matching
// config.IsWithinPatchWindow.
//
// The zero Window is not usable; create one with ParseWindow.
type Window struct {
	spec  string
	start int // minutes since midnight
	end   int
	loc   *time.Location
	open  bool // empty spec: no restriction
}

// ParseWindow parses spec ("HH:MM-HH:MM") and resolves timezone (an IANA name;
// empty means time.Local). An empty spec produces a window that is always
// open. Parsing is strict: a non-empty spec must be exactly eleven characters
// with zero-padded 24-hour hours and minutes.
func ParseWindow(spec, timezone string) (Window, error) {
	loc, err := loadLocation(timezone)
	if err != nil {
		return Window{}, err
	}
	w := Window{spec: spec, loc: loc, open: spec == ""}
	if w.open {
		return w, nil
	}
	start, end, err := parseWindowSpec(spec)
	if err != nil {
		return Window{}, err
	}
	w.start, w.end = start, end
	return w, nil
}

// Within reports whether now falls inside the window. The instant is
// converted to the window's location before its wall-clock minute is
// compared, so the result does not depend on the caller's timezone and DST
// transitions are handled by the local clock.
func (w Window) Within(now time.Time) (bool, error) {
	if w.loc == nil {
		return false, errors.New("schedule: Window is not initialized; use ParseWindow")
	}
	if w.open || w.start == w.end {
		return true, nil
	}
	local := now.In(w.loc)
	minute := local.Hour()*60 + local.Minute()
	if w.end > w.start {
		return minute >= w.start && minute <= w.end, nil
	}
	return minute >= w.start || minute <= w.end, nil
}

func loadLocation(name string) (*time.Location, error) {
	if name == "" {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("schedule: unknown timezone %q: %w", name, err)
	}
	return loc, nil
}

func parseWindowSpec(spec string) (start, end int, err error) {
	const layout = "15:04"
	if len(spec) != len("15:04-15:04") || spec[5] != '-' {
		return 0, 0, fmt.Errorf("schedule: invalid window %q: want HH:MM-HH:MM", spec)
	}
	s, err := time.Parse(layout, spec[:5])
	if err != nil {
		return 0, 0, fmt.Errorf("schedule: invalid window %q: %w", spec, err)
	}
	e, err := time.Parse(layout, spec[6:])
	if err != nil {
		return 0, 0, fmt.Errorf("schedule: invalid window %q: %w", spec, err)
	}
	return s.Hour()*60 + s.Minute(), e.Hour()*60 + e.Minute(), nil
}

// Cron is a parsed five-field cron expression (minute hour day-of-month month
// day-of-week). It follows classic Vixie-cron semantics: when both day fields
// are restricted, a day matches if either matches. Sunday is 0. The zero Cron
// matches nothing.
type Cron struct {
	minute uint64
	hour   uint64
	dom    uint64
	month  uint64
	dow    uint64
}

type cronField struct {
	name string
	min  int
	max  int
}

var cronFields = [5]cronField{
	{"minute", 0, 59},
	{"hour", 0, 23},
	{"day-of-month", 1, 31},
	{"month", 1, 12},
	{"day-of-week", 0, 6},
}

// ParseCron parses a standard five-field cron expression. Every field accepts
// "*", a number, a range "a-b", a comma-separated list of those, and an
// optional "/step" suffix (for example "*/15" or "1-5/2"). Month and weekday
// names are not supported.
func ParseCron(spec string) (Cron, error) {
	fields := strings.Fields(spec)
	if len(fields) != 5 {
		return Cron{}, fmt.Errorf("schedule: invalid cron %q: want 5 fields, got %d", spec, len(fields))
	}
	var bits [5]uint64
	for i, field := range fields {
		v, err := parseCronField(field, cronFields[i].min, cronFields[i].max)
		if err != nil {
			return Cron{}, fmt.Errorf("schedule: invalid cron %q: %s field: %w", spec, cronFields[i].name, err)
		}
		bits[i] = v
	}
	return Cron{minute: bits[0], hour: bits[1], dom: bits[2], month: bits[3], dow: bits[4]}, nil
}

func parseCronField(expr string, min, max int) (uint64, error) {
	if expr == "" {
		return 0, errors.New("empty field")
	}
	var bits uint64
	for _, part := range strings.Split(expr, ",") {
		if part == "" {
			return 0, fmt.Errorf("empty list element in %q", expr)
		}
		base, stepText, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepText)
			if err != nil || n < 1 {
				return 0, fmt.Errorf("invalid step %q", stepText)
			}
			step = n
		}
		lo, hi, err := parseCronRange(base, min, max)
		if err != nil {
			return 0, err
		}
		if hasStep && lo == hi && base != "*" && !strings.Contains(base, "-") {
			// "n/step" means n through the end of the range, as in Vixie cron.
			hi = max
		}
		if step > max-min+1 {
			// A larger step can only match the first value; cap it so the
			// loop below cannot overflow.
			step = max - min + 1
		}
		for v := lo; v <= hi; v += step {
			bits |= 1 << uint(v)
		}
	}
	if bits == 0 {
		return 0, fmt.Errorf("field %q matches no values", expr)
	}
	return bits, nil
}

func parseCronRange(expr string, min, max int) (lo, hi int, err error) {
	if expr == "*" {
		return min, max, nil
	}
	if a, b, ok := strings.Cut(expr, "-"); ok {
		lo, err = parseCronNumber(a, min, max)
		if err != nil {
			return 0, 0, err
		}
		hi, err = parseCronNumber(b, min, max)
		if err != nil {
			return 0, 0, err
		}
		if lo > hi {
			return 0, 0, fmt.Errorf("range %q starts after it ends", expr)
		}
		return lo, hi, nil
	}
	n, err := parseCronNumber(expr, min, max)
	if err != nil {
		return 0, 0, err
	}
	return n, n, nil
}

func parseCronNumber(expr string, min, max int) (int, error) {
	if expr == "" {
		return 0, errors.New("missing number")
	}
	for _, r := range expr {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("invalid number %q", expr)
		}
	}
	n, err := strconv.Atoi(expr)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", expr)
	}
	if n < min || n > max {
		return 0, fmt.Errorf("value %d out of range %d-%d", n, min, max)
	}
	return n, nil
}

var (
	domFull = bitRange(1, 31)
	dowFull = bitRange(0, 6)
)

func bitRange(min, max int) uint64 {
	var bits uint64
	for i := min; i <= max; i++ {
		bits |= 1 << uint(i)
	}
	return bits
}

// Matches reports whether now matches the schedule at minute resolution. The
// clock fields of now are used as-is; convert now to the desired location
// before calling if the schedule is meant for another timezone.
func (c Cron) Matches(now time.Time) bool {
	if c.minute&(1<<uint(now.Minute())) == 0 {
		return false
	}
	if c.hour&(1<<uint(now.Hour())) == 0 {
		return false
	}
	if c.month&(1<<uint(now.Month())) == 0 {
		return false
	}
	return c.dayMatches(now)
}

func (c Cron) dayMatches(now time.Time) bool {
	domMatch := c.dom&(1<<uint(now.Day())) != 0
	dowMatch := c.dow&(1<<uint(now.Weekday())) != 0
	if c.dom != domFull && c.dow != dowFull {
		// Classic cron treats restricted day fields as alternatives.
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

// Next returns the first matching minute strictly after now. It searches at
// most 366 days ahead and reports false when nothing matches in that range
// (for example "0 0 29 2 *" evaluated just after a leap day). The result is in
// now's location.
func (c Cron) Next(now time.Time) (time.Time, bool) {
	if c == (Cron{}) {
		return time.Time{}, false
	}
	t := now.Truncate(time.Minute).Add(time.Minute)
	limit := now.Add(366 * 24 * time.Hour)
	for !t.After(limit) {
		if c.Matches(t) {
			return t, true
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

// QuietHours is a notification quiet window. The zero value is disabled and
// never reports quiet.
type QuietHours struct {
	window  Window
	enabled bool
}

// ParseQuietHours parses a quiet-hours window ("HH:MM-HH:MM") in timezone.
// An empty spec disables quiet hours. Unlike a patch Window, an empty quiet
// window never suppresses notifications.
func ParseQuietHours(spec, timezone string) (QuietHours, error) {
	if strings.TrimSpace(spec) == "" {
		return QuietHours{}, nil
	}
	w, err := ParseWindow(spec, timezone)
	if err != nil {
		return QuietHours{}, err
	}
	return QuietHours{window: w, enabled: true}, nil
}

// InQuietHours reports whether now falls inside the quiet window. It returns
// false for the zero value and for a window that cannot be evaluated.
func (q QuietHours) InQuietHours(now time.Time) bool {
	if !q.enabled {
		return false
	}
	inside, err := q.window.Within(now)
	return err == nil && inside
}

// Policy decides whether a container may be patched at a given time. It
// combines a global Window with per-container overrides taken from a container
// label (highest precedence) or from a container-name map. Invalid overrides
// fall back to the global window and are reported in the reason.
type Policy struct {
	// Global is the fallback window. ParseWindow("", "") makes it always open.
	Global Window
	// Containers maps container names to "HH:MM-HH:MM" overrides. Overrides
	// use Global's timezone.
	Containers map[string]string
	// LabelKey is the container label holding an override. Empty means
	// DefaultPatchWindowLabel.
	LabelKey string
}

// Allowed reports whether containerName may be patched at now and returns a
// human-readable explanation. labels may be nil. A non-empty label value takes
// precedence over Containers[containerName], which takes precedence over
// Global.
func (p Policy) Allowed(now time.Time, containerName string, labels map[string]string) (bool, string) {
	key := p.LabelKey
	if key == "" {
		key = DefaultPatchWindowLabel
	}
	if labels != nil {
		if spec := strings.TrimSpace(labels[key]); spec != "" {
			return p.evaluateOverride(now, spec, fmt.Sprintf("label %q", key))
		}
	}
	if containerName != "" {
		if spec := strings.TrimSpace(p.Containers[containerName]); spec != "" {
			return p.evaluateOverride(now, spec, fmt.Sprintf("container %q", containerName))
		}
	}
	return p.globalAllowed(now)
}

func (p Policy) evaluateOverride(now time.Time, spec, source string) (bool, string) {
	timezone := ""
	if p.Global.loc != nil {
		timezone = p.Global.loc.String()
	}
	w, err := ParseWindow(spec, timezone)
	if err == nil {
		var inside bool
		inside, err = w.Within(now)
		if err == nil {
			if inside {
				return true, fmt.Sprintf("inside %s window %s", source, spec)
			}
			return false, fmt.Sprintf("outside %s window %s", source, spec)
		}
	}
	allowed, reason := p.globalAllowed(now)
	return allowed, fmt.Sprintf("invalid override %q from %s: %v; using global window (%s)", spec, source, err, reason)
}

func (p Policy) globalAllowed(now time.Time) (bool, string) {
	if p.Global.loc == nil {
		return false, "no global window configured"
	}
	if p.Global.open {
		return true, "no global window restriction"
	}
	inside, err := p.Global.Within(now)
	if err != nil {
		return false, fmt.Sprintf("global window error: %v", err)
	}
	if inside {
		return true, "inside global window " + p.Global.spec
	}
	return false, "outside global window " + p.Global.spec
}

// Config holds plain string settings that FromConfig turns into scheduling
// values. A daemon can map its own configuration fields onto it without this
// package importing the daemon types.
type Config struct {
	// PatchWindow is the global patch window ("HH:MM-HH:MM"). Empty means
	// unrestricted.
	PatchWindow string
	// PatchWindowTimezone is the IANA timezone for patch windows. Empty means
	// time.Local.
	PatchWindowTimezone string
	// ContainerWindows maps container names to patch window overrides.
	ContainerWindows map[string]string
	// PatchWindowLabel is the label key for per-container overrides. Empty
	// means DefaultPatchWindowLabel.
	PatchWindowLabel string
	// QuietHours is the notification quiet window ("HH:MM-HH:MM"). Empty
	// disables quiet hours.
	QuietHours string
	// QuietHoursTimezone is the IANA timezone for quiet hours. Empty means
	// time.Local.
	QuietHoursTimezone string
	// Cron is an optional five-field cron expression.
	Cron string
}

// Scheduler bundles the scheduling values built by FromConfig.
type Scheduler struct {
	// Policy resolves per-container patch windows.
	Policy Policy
	// QuietHours suppresses notifications.
	QuietHours QuietHours
	// Cron is nil when Config.Cron was empty.
	Cron *Cron
}

// FromConfig validates the global window, quiet hours and cron expression in
// cfg and builds a Scheduler. Invalid per-container window overrides are not
// fatal: Policy.Allowed reports them and falls back to the global window.
func FromConfig(cfg Config) (Scheduler, error) {
	global, err := ParseWindow(cfg.PatchWindow, cfg.PatchWindowTimezone)
	if err != nil {
		return Scheduler{}, fmt.Errorf("patch window: %w", err)
	}
	quiet, err := ParseQuietHours(cfg.QuietHours, cfg.QuietHoursTimezone)
	if err != nil {
		return Scheduler{}, fmt.Errorf("quiet hours: %w", err)
	}
	s := Scheduler{
		Policy: Policy{
			Global:     global,
			Containers: cfg.ContainerWindows,
			LabelKey:   cfg.PatchWindowLabel,
		},
		QuietHours: quiet,
	}
	if strings.TrimSpace(cfg.Cron) != "" {
		c, err := ParseCron(cfg.Cron)
		if err != nil {
			return Scheduler{}, fmt.Errorf("cron: %w", err)
		}
		s.Cron = &c
	}
	return s, nil
}
