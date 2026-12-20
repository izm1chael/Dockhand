package daemon

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/dockhand/dockhand/internal/docker"
	"github.com/dockhand/dockhand/internal/logging"
	"github.com/dockhand/dockhand/internal/stack"
)

// stackContainer converts a Docker container into the minimal view the stack
// package works with.
func stackContainer(c docker.Container) stack.Container {
	name := ""
	if len(c.Names) > 0 {
		name = c.Names[0]
	}
	return stack.Container{ID: c.ID, Name: name, Labels: c.Labels, Image: c.Image}
}

// hostPlan is the per-host update plan: containers in the order updates should
// start, plus the dependency edges that gate them.
type hostPlan struct {
	containers []docker.Container
	deps       map[string][]string
}

// planHost computes the dependency order for one host. When ordering fails
// (for example on a dependency cycle) it logs the problem and returns the
// original listing order without gates so the pass can still make progress.
func planHost(containers []docker.Container) hostPlan {
	unique := dedupeContainers(containers)
	plan := hostPlan{containers: unique, deps: make(map[string][]string)}

	views := make([]stack.Container, 0, len(unique))
	for _, c := range unique {
		views = append(views, stackContainer(c))
	}
	order, warnings, err := stack.OrderWithWarnings(views)
	if err != nil {
		logging.Get().Warn().Err(err).Msg("dependency ordering failed; falling back to container listing order")
		return plan
	}
	for _, w := range warnings {
		logging.Get().Warn().Str("warning", w).Msg("dependency ordering")
	}

	// Reorder the containers to match the computed stack order. rank is also
	// used as a safety net for the gate edges below: a dependency edge is only
	// kept when it points backwards in the order, which can never deadlock.
	byID := make(map[string]docker.Container, len(unique))
	for _, c := range unique {
		byID[c.ID] = c
	}
	rank := make(map[string]int, len(order))
	for i, id := range order {
		rank[id] = i
	}
	ordered := make([]docker.Container, 0, len(unique))
	for _, id := range order {
		if c, ok := byID[id]; ok {
			ordered = append(ordered, c)
			delete(byID, id)
		}
	}
	// Defensive: keep anything the order did not mention (should not happen).
	for _, c := range unique {
		if _, ok := byID[c.ID]; ok {
			ordered = append(ordered, c)
		}
	}

	plan.containers = ordered
	plan.deps = dependencyEdges(views, rank)
	return plan
}

// dedupeContainers keeps the first occurrence of every container ID so gate
// channels are created exactly once.
func dedupeContainers(containers []docker.Container) []docker.Container {
	seen := make(map[string]struct{}, len(containers))
	out := make([]docker.Container, 0, len(containers))
	for _, c := range containers {
		if _, ok := seen[c.ID]; ok {
			continue
		}
		seen[c.ID] = struct{}{}
		out = append(out, c)
	}
	return out
}

// dependencyEdges resolves the dependency labels into container-ID edges. It
// mirrors the stack package's resolution rules (dockhand.depends_on first,
// then Compose service hints) because the stack package deliberately exposes
// only the resulting order, not the edges.
func dependencyEdges(containers []stack.Container, rank map[string]int) map[string][]string {
	nodes := make(map[string]stack.Container, len(containers))
	for _, c := range containers {
		if _, ok := nodes[c.ID]; !ok {
			nodes[c.ID] = c
		}
	}
	byName := make(map[string][]string, len(nodes))
	byService := make(map[string][]string, len(nodes))
	for id, c := range nodes {
		if name := strings.TrimPrefix(strings.TrimSpace(c.Name), "/"); name != "" {
			byName[name] = append(byName[name], id)
		}
		if project, service, ok := stack.Project(c); ok && service != "" {
			key := project + "\x00" + service
			byService[key] = append(byService[key], id)
		}
	}
	for name := range byName {
		sort.Strings(byName[name])
	}
	for key := range byService {
		sort.Strings(byService[key])
	}

	edges := make(map[string][]string, len(nodes))
	for id, c := range nodes {
		var targets []string
		refs := splitLabelList(c.Labels["dockhand.depends_on"])
		if len(refs) > 0 {
			for _, ref := range refs {
				targets = append(targets, resolveStackReference(ref, nodes, byName)...)
			}
		} else if project, _, ok := stack.Project(c); ok {
			for _, service := range composeDependencyServices(c.Labels["com.docker.compose.depends_on"]) {
				for _, target := range byService[project+"\x00"+service] {
					if target != id {
						targets = append(targets, target)
					}
				}
			}
		}
		edges[id] = earlierTargets(id, targets, rank)
	}
	return edges
}

// earlierTargets keeps only known dependencies that precede id in the stack
// order, de-duplicated. This guarantees the update gate stays acyclic even if
// label resolution ever disagrees with the stack package.
func earlierTargets(id string, targets []string, rank map[string]int) []string {
	if len(targets) == 0 {
		return nil
	}
	selfRank, ok := rank[id]
	if !ok {
		return nil
	}
	seen := make(map[string]struct{}, len(targets))
	out := make([]string, 0, len(targets))
	for _, target := range targets {
		targetRank, known := rank[target]
		if !known || targetRank >= selfRank {
			logging.Get().Warn().Str("container", id).Str("dependency", target).Msg("dropping dependency that does not precede the container in the stack order")
			continue
		}
		if _, dup := seen[target]; dup {
			continue
		}
		seen[target] = struct{}{}
		out = append(out, target)
	}
	return out
}

// splitLabelList splits a comma-separated label value, dropping blank entries.
func splitLabelList(value string) []string {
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

// composeDependencyServices parses com.docker.compose.depends_on entries of
// the form "service:condition:required" into service names.
func composeDependencyServices(value string) []string {
	entries := splitLabelList(value)
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		service := entry
		if i := strings.IndexByte(entry, ':'); i >= 0 {
			service = entry[:i]
		}
		if service = strings.TrimSpace(service); service != "" {
			out = append(out, service)
		}
	}
	return out
}

// resolveStackReference resolves a dependency reference to container IDs. An
// exact ID wins over a name.
func resolveStackReference(ref string, nodes map[string]stack.Container, byName map[string][]string) []string {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "/")
	if ref == "" {
		return nil
	}
	if _, ok := nodes[ref]; ok {
		return []string{ref}
	}
	return byName[ref]
}

// updateGate blocks a container's update until its dependencies have finished.
// Results are recorded per container so a failed dependency skips everything
// that depends on it, directly or transitively.
type updateGate struct {
	mu     sync.Mutex
	done   map[string]chan struct{}
	closed map[string]bool
	failed map[string]bool
	deps   map[string][]string
}

// newUpdateGate creates one completion channel per container.
func newUpdateGate(containers []docker.Container, deps map[string][]string) *updateGate {
	g := &updateGate{
		done:   make(map[string]chan struct{}, len(containers)),
		closed: make(map[string]bool, len(containers)),
		failed: make(map[string]bool, len(containers)),
		deps:   deps,
	}
	for _, c := range containers {
		g.done[c.ID] = make(chan struct{})
	}
	return g
}

// wait blocks until every dependency of id has finished. It returns false
// when the update should be skipped because the context was cancelled or a
// dependency did not succeed.
func (g *updateGate) wait(ctx context.Context, id string) bool {
	for _, dep := range g.deps[id] {
		done, ok := g.done[dep]
		if !ok {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return false
		}
		if g.hasFailed(dep) {
			logging.Get().Warn().Str("container", id).Str("dependency", dep).Msg("skipping update because a dependency did not succeed")
			return false
		}
	}
	return true
}

// hasFailed reports whether a dependency's update failed.
func (g *updateGate) hasFailed(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.failed[id]
}

// finish records the outcome for id and releases its dependents. It is safe to
// call more than once.
func (g *updateGate) finish(id string, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed[id] {
		return
	}
	done, exists := g.done[id]
	if !exists {
		return
	}
	g.closed[id] = true
	g.failed[id] = !ok
	close(done)
}
