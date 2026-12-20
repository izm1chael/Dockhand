package stack

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// composeContainer builds a container carrying the core Compose labels.
func composeContainer(id, project, service, name string, extra map[string]string) Container {
	labels := map[string]string{
		"com.docker.compose.project": project,
		"com.docker.compose.service": service,
	}
	for k, v := range extra {
		labels[k] = v
	}
	return Container{ID: id, Name: name, Labels: labels}
}

// plainContainer builds a container with no labels.
func plainContainer(id, name string) Container {
	return Container{ID: id, Name: name}
}

// boolPtr is the expected value helper for Compat.Enabled.
func boolPtr(v bool) *bool { return &v }

func TestProject(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		container   Container
		wantProject string
		wantService string
		wantOK      bool
	}{
		{
			name: "full compose labels",
			container: Container{Labels: map[string]string{
				"com.docker.compose.project": "shop",
				"com.docker.compose.service": "web",
			}},
			wantProject: "shop",
			wantService: "web",
			wantOK:      true,
		},
		{
			name:        "project only",
			container:   Container{Labels: map[string]string{"com.docker.compose.project": "shop"}},
			wantProject: "shop",
			wantOK:      true,
		},
		{
			name:      "service only is not compose managed",
			container: Container{Labels: map[string]string{"com.docker.compose.service": "web"}},
		},
		{
			name:      "nil labels",
			container: Container{},
		},
		{
			name:      "unrelated labels",
			container: Container{Labels: map[string]string{"dockhand.enable": "true"}},
		},
		{
			name:      "blank project",
			container: Container{Labels: map[string]string{"com.docker.compose.project": "   "}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			project, service, ok := Project(tt.container)
			if project != tt.wantProject || service != tt.wantService || ok != tt.wantOK {
				t.Fatalf("Project() = (%q, %q, %v), want (%q, %q, %v)",
					project, service, ok, tt.wantProject, tt.wantService, tt.wantOK)
			}
		})
	}
}

func TestComposeManaged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		container Container
		want      bool
	}{
		{name: "compose project", container: composeContainer("a", "shop", "web", "web-1", nil), want: true},
		{name: "project only", container: Container{Labels: map[string]string{"com.docker.compose.project": "shop"}}, want: true},
		{name: "service only", container: Container{Labels: map[string]string{"com.docker.compose.service": "web"}}},
		{name: "no labels", container: plainContainer("a", "standalone")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ComposeManaged(tt.container); got != tt.want {
				t.Fatalf("ComposeManaged() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestComposeWarning(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		container    Container
		wantEmpty    bool
		wantContains []string
	}{
		{
			name:      "not compose managed",
			container: plainContainer("a", "standalone"),
			wantEmpty: true,
		},
		{
			name:         "compose managed",
			container:    composeContainer("a", "shop", "web", "shop-web-1", nil),
			wantContains: []string{`"shop"`, `"web"`, "stale"},
		},
		{
			name: "compose metadata included",
			container: composeContainer("a", "shop", "web", "shop-web-1", map[string]string{
				"com.docker.compose.container-number": "1",
				"com.docker.compose.config-hash":      "deadbeef",
				"com.docker.compose.oneoff":           "False",
			}),
			wantContains: []string{"container-number=1", "config-hash=deadbeef", "oneoff=False"},
		},
		{
			name:         "falls back to ID when unnamed",
			container:    Container{ID: "abc123", Labels: map[string]string{"com.docker.compose.project": "shop"}},
			wantContains: []string{`"abc123"`, `"shop"`, "stale"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := ComposeWarning(tt.container)
			if tt.wantEmpty {
				if got != "" {
					t.Fatalf("ComposeWarning() = %q, want empty", got)
				}
				return
			}
			if got == "" {
				t.Fatal("ComposeWarning() = empty, want a warning")
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("ComposeWarning() = %q, want it to contain %q", got, want)
				}
			}
		})
	}
}

func TestGroups(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		containers []Container
		want       map[string][]string
	}{
		{
			name: "groups by project and sorts IDs",
			containers: []Container{
				composeContainer("b", "p1", "web", "p1-web", nil),
				composeContainer("a", "p1", "db", "p1-db", nil),
				composeContainer("c", "p2", "api", "p2-api", nil),
			},
			want: map[string][]string{"p1": {"a", "b"}, "p2": {"c"}},
		},
		{
			name: "omits containers without a compose project",
			containers: []Container{
				plainContainer("standalone", "standalone"),
				composeContainer("a", "p1", "web", "p1-web", nil),
			},
			want: map[string][]string{"p1": {"a"}},
		},
		{
			name:       "empty input",
			containers: nil,
			want:       map[string][]string{},
		},
		{
			name: "deduplicates IDs",
			containers: []Container{
				composeContainer("a", "p1", "web", "p1-web", nil),
				composeContainer("a", "p1", "web", "p1-web", nil),
			},
			want: map[string][]string{"p1": {"a"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Groups(tt.containers)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Groups() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestOrder(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		containers   []Container
		want         []string
		wantWarnings []string
		wantErr      string
	}{
		{
			name: "independent containers sorted by project then service",
			containers: []Container{
				composeContainer("b-api", "b", "api", "b-api", nil),
				composeContainer("a-web", "a", "web", "a-web", nil),
				composeContainer("a-db", "a", "db", "a-db", nil),
			},
			want: []string{"a-db", "a-web", "b-api"},
		},
		{
			name: "compose-less containers sorted by name",
			containers: []Container{
				plainContainer("2", "bravo"),
				plainContainer("1", "alpha"),
				plainContainer("3", "charlie"),
			},
			want: []string{"1", "2", "3"},
		},
		{
			name: "ties broken by ID",
			containers: []Container{
				plainContainer("b", "same"),
				plainContainer("a", "same"),
			},
			want: []string{"a", "b"},
		},
		{
			name: "explicit dependency by name",
			containers: []Container{
				{ID: "a", Name: "alpha", Labels: map[string]string{"dockhand.depends_on": "zeta"}},
				plainContainer("z", "zeta"),
			},
			want: []string{"z", "a"},
		},
		{
			name: "explicit dependency by ID",
			containers: []Container{
				{ID: "a", Name: "alpha", Labels: map[string]string{"dockhand.depends_on": "z"}},
				plainContainer("z", "zeta"),
			},
			want: []string{"z", "a"},
		},
		{
			name: "transitive dependency chain",
			containers: []Container{
				{ID: "c", Name: "charlie", Labels: map[string]string{"dockhand.depends_on": "b"}},
				{ID: "b", Name: "bravo", Labels: map[string]string{"dockhand.depends_on": "a"}},
				plainContainer("a", "alpha"),
			},
			want: []string{"a", "b", "c"},
		},
		{
			name: "comma separated dependencies with whitespace and duplicates",
			containers: []Container{
				{ID: "c", Name: "charlie", Labels: map[string]string{"dockhand.depends_on": " a, b , a "}},
				plainContainer("a", "alpha"),
				plainContainer("b", "bravo"),
			},
			want: []string{"a", "b", "c"},
		},
		{
			name: "unknown dependency warns but still orders",
			containers: []Container{
				{ID: "a", Name: "alpha", Labels: map[string]string{"dockhand.depends_on": "ghost"}},
			},
			want:         []string{"a"},
			wantWarnings: []string{`container "alpha" depends on unknown container "ghost"`},
		},
		{
			name: "compose service dependency fallback",
			containers: []Container{
				composeContainer("a", "p", "api", "p-api", map[string]string{
					"com.docker.compose.depends_on": "web:service_started:true",
				}),
				composeContainer("w", "p", "web", "p-web", nil),
			},
			want: []string{"w", "a"},
		},
		{
			name: "explicit label overrides compose fallback",
			containers: []Container{
				composeContainer("a", "p", "api", "p-api", map[string]string{
					"com.docker.compose.depends_on": "web:service_started:true",
					"dockhand.depends_on":           "p-db",
				}),
				composeContainer("d", "p", "db", "p-db", nil),
				composeContainer("w", "p", "web", "p-web", nil),
			},
			want: []string{"d", "a", "w"},
		},
		{
			name: "empty explicit label falls back to compose",
			containers: []Container{
				composeContainer("a", "p", "api", "p-api", map[string]string{
					"com.docker.compose.depends_on": "web:service_started:true",
					"dockhand.depends_on":           "  ",
				}),
				composeContainer("w", "p", "web", "p-web", nil),
			},
			want: []string{"w", "a"},
		},
		{
			name: "compose replicas all precede the dependent service",
			containers: []Container{
				composeContainer("w1", "p", "web", "p-web-1", nil),
				composeContainer("w2", "p", "web", "p-web-2", nil),
				composeContainer("a", "p", "api", "p-api", map[string]string{
					"com.docker.compose.depends_on": "web:service_started:true",
				}),
			},
			want: []string{"w1", "w2", "a"},
		},
		{
			name: "unknown compose service warns",
			containers: []Container{
				composeContainer("a", "p", "api", "p-api", map[string]string{
					"com.docker.compose.depends_on": "ghost:service_started:true",
				}),
			},
			want:         []string{"a"},
			wantWarnings: []string{`container "p-api" depends on unknown compose service "ghost" in project "p"`},
		},
		{
			name: "compose dependency is scoped to its project",
			containers: []Container{
				composeContainer("a", "p1", "api", "p1-api", map[string]string{
					"com.docker.compose.depends_on": "web:service_started:true",
				}),
				composeContainer("w", "p2", "web", "p2-web", nil),
			},
			want:         []string{"a", "w"},
			wantWarnings: []string{`container "p1-api" depends on unknown compose service "web" in project "p1"`},
		},
		{
			name: "dependency name with leading slash matches",
			containers: []Container{
				{ID: "d", Name: "/db"},
				{ID: "a", Name: "app", Labels: map[string]string{"dockhand.depends_on": "db"}},
			},
			want: []string{"d", "a"},
		},
		{
			name: "duplicate names resolve to every container",
			containers: []Container{
				plainContainer("w1", "worker"),
				plainContainer("w2", "worker"),
				{ID: "a", Name: "app", Labels: map[string]string{"dockhand.depends_on": "worker"}},
			},
			want: []string{"w1", "w2", "a"},
		},
		{
			name: "cycle is an error naming the cycle",
			containers: []Container{
				{ID: "a", Name: "alpha", Labels: map[string]string{"dockhand.depends_on": "b"}},
				{ID: "b", Name: "bravo", Labels: map[string]string{"dockhand.depends_on": "a"}},
			},
			wantErr: "a -> b -> a",
		},
		{
			name: "self dependency is a cycle",
			containers: []Container{
				{ID: "a", Name: "alpha", Labels: map[string]string{"dockhand.depends_on": "a"}},
			},
			wantErr: "a -> a",
		},
		{
			name:       "empty input",
			containers: nil,
			want:       []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, warnings, err := OrderWithWarnings(tt.containers)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("OrderWithWarnings() error = %v, want error containing %q", err, tt.wantErr)
				}
				if got != nil {
					t.Errorf("OrderWithWarnings() order = %v on error, want nil", got)
				}
			} else {
				if err != nil {
					t.Fatalf("OrderWithWarnings() unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("OrderWithWarnings() order = %v, want %v", got, tt.want)
				}
			}
			if !reflect.DeepEqual(warnings, tt.wantWarnings) {
				t.Errorf("OrderWithWarnings() warnings = %v, want %v", warnings, tt.wantWarnings)
			}

			// Order must agree with OrderWithWarnings while dropping warnings.
			gotOrder, orderErr := Order(tt.containers)
			if tt.wantErr != "" {
				if orderErr == nil {
					t.Fatal("Order() error = nil, want cycle error")
				}
				return
			}
			if orderErr != nil {
				t.Fatalf("Order() unexpected error: %v", orderErr)
			}
			if !reflect.DeepEqual(gotOrder, tt.want) {
				t.Errorf("Order() = %v, want %v", gotOrder, tt.want)
			}
		})
	}
}

func TestCompatFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		want   Compat
	}{
		{
			name: "no labels",
		},
		{
			name:   "watchtower enabled",
			labels: map[string]string{"com.centurylinklabs.watchtower.enable": "true"},
			want:   Compat{Enabled: boolPtr(true)},
		},
		{
			name:   "watchtower enabled numeric",
			labels: map[string]string{"com.centurylinklabs.watchtower.enable": "1"},
			want:   Compat{Enabled: boolPtr(true)},
		},
		{
			name:   "watchtower disabled",
			labels: map[string]string{"com.centurylinklabs.watchtower.enable": "false"},
			want:   Compat{Enabled: boolPtr(false)},
		},
		{
			name:   "invalid watchtower enable leaves enabled unset",
			labels: map[string]string{"com.centurylinklabs.watchtower.enable": "maybe"},
		},
		{
			name: "dockhand enable overrides watchtower disable",
			labels: map[string]string{
				"com.centurylinklabs.watchtower.enable": "false",
				"dockhand.enable":                       "true",
			},
			want: Compat{Enabled: boolPtr(true)},
		},
		{
			name: "dockhand disable overrides watchtower enable",
			labels: map[string]string{
				"com.centurylinklabs.watchtower.enable": "true",
				"dockhand.enable":                       "true",
				"dockhand.disable":                      "true",
			},
			want: Compat{Enabled: boolPtr(false)},
		},
		{
			name: "dockhand disable false does not override watchtower",
			labels: map[string]string{
				"com.centurylinklabs.watchtower.enable": "true",
				"dockhand.disable":                      "false",
			},
			want: Compat{Enabled: boolPtr(true)},
		},
		{
			name: "invalid dockhand enable falls back to watchtower",
			labels: map[string]string{
				"com.centurylinklabs.watchtower.enable": "true",
				"dockhand.enable":                       "nope",
			},
			want: Compat{Enabled: boolPtr(true)},
		},
		{
			name:   "monitor only",
			labels: map[string]string{"com.centurylinklabs.watchtower.monitor-only": "true"},
			want:   Compat{MonitorOnly: true},
		},
		{
			name:   "monitor only invalid",
			labels: map[string]string{"com.centurylinklabs.watchtower.monitor-only": "sometimes"},
		},
		{
			name:   "no pull",
			labels: map[string]string{"com.centurylinklabs.watchtower.no-pull": "true"},
			want:   Compat{NoPull: true},
		},
		{
			name:   "stop timeout duration",
			labels: map[string]string{"com.centurylinklabs.watchtower.stop-timeout": "10s"},
			want:   Compat{StopTimeout: 10 * time.Second},
		},
		{
			name:   "stop timeout compound duration",
			labels: map[string]string{"com.centurylinklabs.watchtower.stop-timeout": "1m30s"},
			want:   Compat{StopTimeout: 90 * time.Second},
		},
		{
			name:   "stop timeout plain seconds",
			labels: map[string]string{"com.centurylinklabs.watchtower.stop-timeout": "30"},
			want:   Compat{StopTimeout: 30 * time.Second},
		},
		{
			name:   "stop timeout invalid",
			labels: map[string]string{"com.centurylinklabs.watchtower.stop-timeout": "soon"},
		},
		{
			name: "lifecycle checks",
			labels: map[string]string{
				"com.centurylinklabs.watchtower.lifecycle.pre-check":  "echo pre",
				"com.centurylinklabs.watchtower.lifecycle.post-check": "echo post",
			},
			want: Compat{PreCheck: "echo pre", PostCheck: "echo post"},
		},
		{
			name: "hyphenated lifecycle checks are accepted",
			labels: map[string]string{
				"com.centurylinklabs.watchtower.lifecycle-pre-check":  "echo pre",
				"com.centurylinklabs.watchtower.lifecycle-post-check": "echo post",
			},
			want: Compat{PreCheck: "echo pre", PostCheck: "echo post"},
		},
		{
			name: "dotted lifecycle check wins over hyphenated",
			labels: map[string]string{
				"com.centurylinklabs.watchtower.lifecycle.pre-check":  "dotted",
				"com.centurylinklabs.watchtower.lifecycle-pre-check":  "hyphenated",
				"com.centurylinklabs.watchtower.lifecycle.post-check": "dotted",
				"com.centurylinklabs.watchtower.lifecycle-post-check": "hyphenated",
			},
			want: Compat{PreCheck: "dotted", PostCheck: "dotted"},
		},
		{
			name: "all labels together",
			labels: map[string]string{
				"com.centurylinklabs.watchtower.enable":               "false",
				"com.centurylinklabs.watchtower.monitor-only":         "true",
				"com.centurylinklabs.watchtower.no-pull":              "true",
				"com.centurylinklabs.watchtower.stop-timeout":         "20s",
				"com.centurylinklabs.watchtower.lifecycle.pre-check":  "pre",
				"com.centurylinklabs.watchtower.lifecycle.post-check": "post",
				"dockhand.enable": "true",
			},
			want: Compat{
				Enabled:     boolPtr(true),
				MonitorOnly: true,
				NoPull:      true,
				StopTimeout: 20 * time.Second,
				PreCheck:    "pre",
				PostCheck:   "post",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := CompatFor(Container{ID: "c", Labels: tt.labels})
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("CompatFor() = %#v, want %#v", got, tt.want)
			}
		})
	}
}
