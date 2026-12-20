// Package stack contains the pure logic behind Dockhand's compose/stack
// awareness: detecting Docker Compose membership from container labels,
// warning about updates made outside Compose, ordering updates by declared
// dependencies, mapping Watchtower compatibility labels, and grouping
// containers per Compose project.
//
// Nothing in this package talks to the Docker daemon; containers are
// represented by the minimal [Container] view so callers can convert their own
// container type into it.
package stack

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Docker Compose labels.
const (
	labelComposeProject         = "com.docker.compose.project"
	labelComposeService         = "com.docker.compose.service"
	labelComposeContainerNumber = "com.docker.compose.container-number"
	labelComposeConfigHash      = "com.docker.compose.config-hash"
	labelComposeOneoff          = "com.docker.compose.oneoff"
	labelComposeDependsOn       = "com.docker.compose.depends_on"
)

// Dockhand's own labels.
const (
	labelDependsOn       = "dockhand.depends_on"
	labelDockhandEnable  = "dockhand.enable"
	labelDockhandDisable = "dockhand.disable"
)

// Watchtower compatibility labels.
const (
	labelWatchtowerEnable      = "com.centurylinklabs.watchtower.enable"
	labelWatchtowerMonitorOnly = "com.centurylinklabs.watchtower.monitor-only"
	labelWatchtowerNoPull      = "com.centurylinklabs.watchtower.no-pull"
	labelWatchtowerStopTimeout = "com.centurylinklabs.watchtower.stop-timeout"
	labelWatchtowerPreCheck    = "com.centurylinklabs.watchtower.lifecycle.pre-check"
	labelWatchtowerPostCheck   = "com.centurylinklabs.watchtower.lifecycle.post-check"

	// The hyphenated lifecycle spellings are accepted too; the dotted forms
	// above win when both are present.
	labelWatchtowerPreCheckAlt  = "com.centurylinklabs.watchtower.lifecycle-pre-check"
	labelWatchtowerPostCheckAlt = "com.centurylinklabs.watchtower.lifecycle-post-check"
)

// Container is the minimal view of a container that stack logic needs. The
// daemon converts its own container type into this shape.
type Container struct {
	// ID uniquely identifies the container.
	ID string
	// Name is the container name. A leading slash, as returned by the Docker
	// API, is accepted and ignored when matching dependencies.
	Name string
	// Labels are the container's labels.
	Labels map[string]string
	// Image is the container's image reference.
	Image string
}

// label returns the value of the named label, or "" when it is absent. A nil
// Labels map is treated as empty.
func (c Container) label(key string) string {
	return c.Labels[key]
}

// boolLabel parses the named label as a boolean. ok is false when the label is
// absent or is not a value accepted by [strconv.ParseBool].
func (c Container) boolLabel(key string) (value, ok bool) {
	raw, present := c.Labels[key]
	if !present {
		return false, false
	}
	value, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, false
	}
	return value, true
}

// containerName returns the container name without Docker's leading slash.
func containerName(c Container) string {
	return strings.TrimPrefix(strings.TrimSpace(c.Name), "/")
}

// displayName returns the name used in human-readable messages.
func displayName(c Container) string {
	if name := containerName(c); name != "" {
		return name
	}
	return c.ID
}

// Project reports the Docker Compose project and service a container belongs
// to. ok is false when the container has no compose project label, which means
// it is not managed by Compose.
func Project(c Container) (project, service string, ok bool) {
	project = strings.TrimSpace(c.label(labelComposeProject))
	if project == "" {
		return "", "", false
	}
	return project, strings.TrimSpace(c.label(labelComposeService)), true
}

// ComposeManaged reports whether the container is managed by Docker Compose.
func ComposeManaged(c Container) bool {
	_, _, ok := Project(c)
	return ok
}

// ComposeWarning returns "" for containers that are not Compose-managed. For a
// Compose-managed container it returns a warning explaining that updating the
// container outside Compose leaves the Compose metadata (container number,
// config hash and one-off flag) stale.
func ComposeWarning(c Container) string {
	project, service, ok := Project(c)
	if !ok {
		return ""
	}

	var meta []string
	if v := c.label(labelComposeContainerNumber); v != "" {
		meta = append(meta, "container-number="+v)
	}
	if v := c.label(labelComposeConfigHash); v != "" {
		meta = append(meta, "config-hash="+v)
	}
	if v := c.label(labelComposeOneoff); v != "" {
		meta = append(meta, "oneoff="+v)
	}

	msg := fmt.Sprintf("container %q is managed by Docker Compose project %q", displayName(c), project)
	if service != "" {
		msg += fmt.Sprintf(" (service %q)", service)
	}
	if len(meta) > 0 {
		msg += " [" + strings.Join(meta, ", ") + "]"
	}
	return msg + "; updating it outside compose leaves compose metadata stale"
}

// Groups groups Compose-managed containers by project. Each project maps to
// the sorted IDs of its containers. Containers without a Compose project are
// not part of any stack and are omitted.
func Groups(containers []Container) map[string][]string {
	groups := make(map[string][]string)
	for _, c := range containers {
		project, _, ok := Project(c)
		if !ok {
			continue
		}
		groups[project] = append(groups[project], c.ID)
	}
	for project, ids := range groups {
		slices.Sort(ids)
		groups[project] = slices.Compact(ids)
	}
	return groups
}

// Order returns the container IDs in an order that updates dependencies
// before the containers that depend on them. Unknown dependency references are
// ignored; use [OrderWithWarnings] to see them. A dependency cycle is returned
// as an error naming the cycle.
func Order(containers []Container) ([]string, error) {
	order, _, err := OrderWithWarnings(containers)
	return order, err
}

// OrderWithWarnings is like [Order] but also returns human-readable warnings,
// for example when a dependency references a container that is not in the
// input. Warnings are sorted and de-duplicated.
//
// Dependencies come from the dockhand.depends_on label (comma-separated
// container names or IDs). When that label is absent or empty, Compose service
// dependency hints from com.docker.compose.depends_on are used instead; each
// entry looks like "service:condition:required" and resolves to every
// container of that service in the same Compose project.
//
// The order is stable: among containers whose dependencies are already
// satisfied, Compose project, then service, then name and ID decide. On a
// cycle the returned order is nil.
func OrderWithWarnings(containers []Container) (order, warnings []string, err error) {
	nodes := make(map[string]Container, len(containers))
	for _, c := range containers {
		if _, exists := nodes[c.ID]; !exists {
			nodes[c.ID] = c
		}
	}

	// Index containers by name and by compose project/service so dependency
	// references can be resolved.
	byName := make(map[string][]string, len(nodes))
	byService := make(map[string][]string, len(nodes))
	for id, c := range nodes {
		if name := containerName(c); name != "" {
			byName[name] = append(byName[name], id)
		}
		if project, service, ok := Project(c); ok && service != "" {
			byService[serviceKey(project, service)] = append(byService[serviceKey(project, service)], id)
		}
	}
	for name := range byName {
		sort.Strings(byName[name])
	}
	for key := range byService {
		sort.Strings(byService[key])
	}

	deps := make(map[string]map[string]struct{}, len(nodes))
	for id := range nodes {
		deps[id] = make(map[string]struct{})
	}

	var warns []string
	for id, c := range nodes {
		explicit := explicitDependencies(c)
		if len(explicit) > 0 {
			for _, ref := range explicit {
				targets := resolveReference(ref, nodes, byName)
				if len(targets) == 0 {
					warns = append(warns, fmt.Sprintf("container %q depends on unknown container %q", displayName(c), ref))
					continue
				}
				for _, target := range targets {
					deps[id][target] = struct{}{}
				}
			}
			continue
		}

		// Fall back to Compose service dependency hints.
		project, _, ok := Project(c)
		if !ok {
			continue
		}
		for _, service := range composeDependencies(c) {
			targets := byService[serviceKey(project, service)]
			if len(targets) == 0 {
				warns = append(warns, fmt.Sprintf("container %q depends on unknown compose service %q in project %q", displayName(c), service, project))
				continue
			}
			for _, target := range targets {
				if target != id {
					deps[id][target] = struct{}{}
				}
			}
		}
	}

	order = make([]string, 0, len(nodes))
	indegree := make(map[string]int, len(nodes))
	dependents := make(map[string][]string, len(nodes))
	for id, ds := range deps {
		indegree[id] = len(ds)
		for dep := range ds {
			dependents[dep] = append(dependents[dep], id)
		}
	}

	ready := make([]string, 0, len(nodes))
	for id := range nodes {
		if indegree[id] == 0 {
			ready = append(ready, id)
		}
	}
	sortReady(ready, nodes)

	for len(ready) > 0 {
		id := ready[0]
		ready = ready[1:]
		order = append(order, id)
		for _, dependent := range dependents[id] {
			indegree[dependent]--
			if indegree[dependent] == 0 {
				ready = append(ready, dependent)
				sortReady(ready, nodes)
			}
		}
	}

	slices.Sort(warns)
	warnings = slices.Compact(warns)

	if len(order) != len(nodes) {
		remaining := make(map[string]bool, len(nodes)-len(order))
		for id := range nodes {
			if indegree[id] > 0 {
				remaining[id] = true
			}
		}
		cycle := findCycle(remaining, deps, nodes)
		return nil, warnings, fmt.Errorf("stack: dependency cycle: %s", strings.Join(cycle, " -> "))
	}
	return order, warnings, nil
}

// serviceKey builds the composite key for the project/service index.
func serviceKey(project, service string) string {
	return project + "\x00" + service
}

// explicitDependencies parses the dockhand.depends_on label into trimmed,
// non-empty references.
func explicitDependencies(c Container) []string {
	return splitList(c.label(labelDependsOn))
}

// composeDependencies parses com.docker.compose.depends_on. Each entry has the
// form "service:condition:required" (extra fields are ignored) and the service
// is the first field.
func composeDependencies(c Container) []string {
	entries := splitList(c.label(labelComposeDependsOn))
	services := make([]string, 0, len(entries))
	for _, entry := range entries {
		service := entry
		if i := strings.IndexByte(entry, ':'); i >= 0 {
			service = entry[:i]
		}
		service = strings.TrimSpace(service)
		if service != "" {
			services = append(services, service)
		}
	}
	return services
}

// splitList splits a comma-separated label value, dropping blank entries.
func splitList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// resolveReference resolves a dependency reference to container IDs. An exact
// ID wins over a name; a name may match more than one container.
func resolveReference(ref string, nodes map[string]Container, byName map[string][]string) []string {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "/")
	if ref == "" {
		return nil
	}
	if _, ok := nodes[ref]; ok {
		return []string{ref}
	}
	return byName[ref]
}

// lessContainer defines the stable ordering used for independent containers:
// Compose project, then service, then name, then ID.
func lessContainer(a, b Container) bool {
	ap, as, _ := Project(a)
	bp, bs, _ := Project(b)
	if ap != bp {
		return ap < bp
	}
	if as != bs {
		return as < bs
	}
	if an, bn := containerName(a), containerName(b); an != bn {
		return an < bn
	}
	return a.ID < b.ID
}

// sortReady sorts a ready queue in place.
func sortReady(ids []string, nodes map[string]Container) {
	sort.Slice(ids, func(i, j int) bool {
		return lessContainer(nodes[ids[i]], nodes[ids[j]])
	})
}

// findCycle returns one dependency cycle among the remaining nodes, with the
// starting node repeated at the end. It returns nil if there is no cycle.
func findCycle(remaining map[string]bool, deps map[string]map[string]struct{}, nodes map[string]Container) []string {
	const (
		unvisited = 0
		onPath    = 1
		done      = 2
	)
	color := make(map[string]int, len(remaining))
	var path []string
	var cycle []string

	var visit func(id string) bool
	visit = func(id string) bool {
		color[id] = onPath
		path = append(path, id)

		next := make([]string, 0, len(deps[id]))
		for dep := range deps[id] {
			if remaining[dep] {
				next = append(next, dep)
			}
		}
		sortReady(next, nodes)

		for _, dep := range next {
			switch color[dep] {
			case onPath:
				for i, p := range path {
					if p == dep {
						cycle = append(append([]string{}, path[i:]...), dep)
						return true
					}
				}
			case unvisited:
				if visit(dep) {
					return true
				}
			}
		}

		path = path[:len(path)-1]
		color[id] = done
		return false
	}

	starts := make([]string, 0, len(remaining))
	for id := range remaining {
		starts = append(starts, id)
	}
	sortReady(starts, nodes)

	for _, id := range starts {
		if color[id] == unvisited && visit(id) {
			break
		}
	}
	return cycle
}

// Compat is the normalized form of the Watchtower and Dockhand labels that
// control whether and how a container is updated.
type Compat struct {
	// Enabled reports whether the container is eligible for updates. nil means
	// no label expressed an opinion, so the caller's default applies.
	Enabled *bool
	// MonitorOnly reports updates without restarting the container.
	MonitorOnly bool
	// NoPull reports that the image must not be pulled.
	NoPull bool
	// StopTimeout is how long to wait for the container to stop before it is
	// killed. Zero means the label was absent or invalid.
	StopTimeout time.Duration
	// PreCheck is the command to run before updating the container.
	PreCheck string
	// PostCheck is the command to run after updating the container.
	PostCheck string
}

// CompatFor maps a container's Watchtower compatibility labels onto [Compat].
// Dockhand's own labels take precedence: dockhand.disable=true always wins,
// then dockhand.enable, and only then com.centurylinklabs.watchtower.enable.
func CompatFor(c Container) Compat {
	var compat Compat

	switch {
	case truthy(c, labelDockhandDisable):
		compat.Enabled = boolPointer(false)
	default:
		if v, ok := c.boolLabel(labelDockhandEnable); ok {
			compat.Enabled = boolPointer(v)
		} else if v, ok := c.boolLabel(labelWatchtowerEnable); ok {
			compat.Enabled = boolPointer(v)
		}
	}

	compat.MonitorOnly, _ = c.boolLabel(labelWatchtowerMonitorOnly)
	compat.NoPull, _ = c.boolLabel(labelWatchtowerNoPull)
	compat.StopTimeout = parseStopTimeout(c.label(labelWatchtowerStopTimeout))
	compat.PreCheck = firstLabel(c, labelWatchtowerPreCheck, labelWatchtowerPreCheckAlt)
	compat.PostCheck = firstLabel(c, labelWatchtowerPostCheck, labelWatchtowerPostCheckAlt)

	return compat
}

// truthy reports whether the named label parses as true.
func truthy(c Container, key string) bool {
	v, ok := c.boolLabel(key)
	return ok && v
}

// boolPointer returns a pointer to v, used for the tri-state Enabled field.
func boolPointer(v bool) *bool {
	return &v
}

// parseStopTimeout accepts a Go duration ("10s") or a plain number of seconds
// ("30"). It returns zero when the value is absent or invalid.
func parseStopTimeout(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if d, err := time.ParseDuration(value); err == nil {
		return d
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.Duration(seconds) * time.Second
	}
	return 0
}

// firstLabel returns the first non-empty value among the named labels.
func firstLabel(c Container, keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(c.label(key)); v != "" {
			return v
		}
	}
	return ""
}
