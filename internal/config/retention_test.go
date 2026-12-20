package config_test

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dockhand/dockhand/internal/config"
	"github.com/dockhand/dockhand/internal/retention"
)

func TestParseRollbackRetention(t *testing.T) {
	tests := []struct {
		spec    string
		want    retention.Policy
		wantErr string
	}{
		{spec: "", want: retention.Policy{}},
		{spec: "none", want: retention.Policy{}},
		{spec: " NONE ", want: retention.Policy{}},
		{spec: "keep-last:3", want: retention.Policy{KeepLastN: 3}},
		{spec: "age:168h", want: retention.Policy{KeepFor: 168 * time.Hour}},
		{spec: "keep-last:3, age:168h", want: retention.Policy{KeepLastN: 3, KeepFor: 168 * time.Hour}},
		{spec: "age:90m,keep-last:0", want: retention.Policy{KeepFor: 90 * time.Minute}},
		{spec: "keep-last:0", want: retention.Policy{}},
		{spec: "bogus", wantErr: "unknown rollback retention rule"},
		{spec: "keep-last", wantErr: "needs a value"},
		{spec: "keep-last:", wantErr: "needs a value"},
		{spec: "keep-last:x", wantErr: "invalid rollback keep-last count"},
		{spec: "keep-last:-1", wantErr: "must not be negative"},
		{spec: "age:soon", wantErr: "invalid rollback max age"},
		{spec: "age:-1h", wantErr: "must not be negative"},
		{spec: "keep-last:1,keep-last:2", wantErr: "duplicate"},
		{spec: "keep-last:1,,age:1h", wantErr: "empty rule"},
	}
	for _, tt := range tests {
		t.Run(tt.spec, func(t *testing.T) {
			got, err := config.ParseRollbackRetention(tt.spec)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ParseRollbackRetention(%q) = %+v, %v; want error containing %q", tt.spec, got, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRollbackRetention(%q): %v", tt.spec, err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ParseRollbackRetention(%q) = %+v, want %+v", tt.spec, got, tt.want)
			}
		})
	}
}

func TestRollbackRetentionEnabled(t *testing.T) {
	for spec, want := range map[string]bool{
		"":            false,
		"none":        false,
		" NONE ":      false,
		"keep-last:3": true,
		"age:1h":      true,
	} {
		if got := config.RollbackRetentionEnabled(spec); got != want {
			t.Errorf("RollbackRetentionEnabled(%q) = %v, want %v", spec, got, want)
		}
	}
}

func TestValidateValuesRetentionSettings(t *testing.T) {
	valid := config.DefaultConfig()
	valid.RollbackRetention = "keep-last:3,age:168h"
	valid.ImageCleanup = "keep-last:2"
	if err := valid.ValidateValues(); err != nil {
		t.Fatalf("valid retention settings rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"invalid rollback retention", func(c *config.Config) { c.RollbackRetention = "sometimes" }},
		{"invalid rollback count", func(c *config.Config) { c.RollbackRetention = "keep-last:x" }},
		{"invalid image cleanup", func(c *config.Config) { c.ImageCleanup = "sometimes" }},
		{"invalid image cleanup count", func(c *config.Config) { c.ImageCleanup = "keep-last:-1" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(cfg)
			if err := cfg.ValidateValues(); err == nil {
				t.Fatal("expected validation error, got nil")
			}
		})
	}
}

func TestImageCleanupPolicyDefault(t *testing.T) {
	cfg := config.DefaultConfig()
	policy, err := cfg.ImageCleanupPolicy()
	if err != nil {
		t.Fatalf("ImageCleanupPolicy: %v", err)
	}
	if policy.Mode != retention.ImageModeOld {
		t.Fatalf("default image cleanup = %q, want %q", policy.Mode, retention.ImageModeOld)
	}
	// An empty value (for example an empty environment override) keeps the
	// historical default instead of becoming an invalid empty policy.
	cfg.ImageCleanup = ""
	if policy, err = cfg.ImageCleanupPolicy(); err != nil || policy.Mode != retention.ImageModeOld {
		t.Fatalf("empty image cleanup = %+v, %v; want old", policy, err)
	}
}
