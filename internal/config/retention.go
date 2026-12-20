package config

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/dockhand/dockhand/internal/retention"
)

// Default values for the retention-related settings. They preserve the
// historical behavior: no rollback points are kept and the old image of an
// updated container is removed.
const (
	DefaultRollbackRetention = "none"
	DefaultImageCleanup      = "old"
)

// ParseRollbackRetention parses a rollback retention specification.
//
// Accepted forms are "none" (or the empty string), "keep-last:N",
// "age:DURATION" and a comma-separated combination of both, for example
// "keep-last:3,age:168h". N must be a non-negative integer and DURATION is a
// Go duration such as "168h". Surrounding space is ignored. The result is
// validated with retention.Policy.Validate before it is returned.
func ParseRollbackRetention(spec string) (retention.Policy, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || strings.EqualFold(spec, "none") {
		return retention.Policy{}, nil
	}

	var p retention.Policy
	seen := make(map[string]bool)
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return retention.Policy{}, fmt.Errorf("invalid rollback retention %q: empty rule", spec)
		}
		key, value, ok := strings.Cut(part, ":")
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "keep-last", "age":
			if !ok || value == "" {
				return retention.Policy{}, fmt.Errorf("rollback retention rule %q needs a value, for example %q", part, "keep-last:3")
			}
		default:
			return retention.Policy{}, fmt.Errorf("unknown rollback retention rule %q", key)
		}
		if seen[key] {
			return retention.Policy{}, fmt.Errorf("duplicate rollback retention rule %q", key)
		}
		seen[key] = true

		switch key {
		case "keep-last":
			n, err := strconv.Atoi(value)
			if err != nil {
				return retention.Policy{}, fmt.Errorf("invalid rollback keep-last count %q: %w", value, err)
			}
			p.KeepLastN = n
		case "age":
			d, err := time.ParseDuration(value)
			if err != nil {
				return retention.Policy{}, fmt.Errorf("invalid rollback max age %q: %w", value, err)
			}
			p.KeepFor = d
		}
	}

	if err := p.Validate(); err != nil {
		return retention.Policy{}, fmt.Errorf("invalid rollback retention %q: %w", spec, err)
	}
	return p, nil
}

// RollbackRetentionEnabled reports whether a rollback retention specification
// keeps replaced containers. The empty string and "none" disable it.
func RollbackRetentionEnabled(spec string) bool {
	spec = strings.TrimSpace(spec)
	return spec != "" && !strings.EqualFold(spec, "none")
}

// RollbackRetentionPolicy returns the parsed rollback retention policy. An
// empty value means the default ("none").
func (c *Config) RollbackRetentionPolicy() (retention.Policy, error) {
	spec := DefaultRollbackRetention
	if c != nil && strings.TrimSpace(c.RollbackRetention) != "" {
		spec = c.RollbackRetention
	}
	return ParseRollbackRetention(spec)
}

// ImageCleanupPolicy returns the parsed image cleanup policy. An empty value
// means the default ("old").
func (c *Config) ImageCleanupPolicy() (retention.ImagePolicy, error) {
	spec := DefaultImageCleanup
	if c != nil && strings.TrimSpace(c.ImageCleanup) != "" {
		spec = c.ImageCleanup
	}
	return retention.ParseImagePolicy(spec)
}
