// Package plan computes read-only reconciliation plans for one inventory.
package plan

import (
	"fmt"
	"sort"
	"strings"

	"frmnt/internal/model"
)

type Input struct {
	Snapshot   model.Snapshot
	Desired    []model.ID
	Protected  []model.ID
	Managed    []model.ID
	Enabled    map[model.Kind]bool
	AllowDrift bool
	Remove     []model.ID
}

type Action struct {
	ID     model.ID `json:"id"`
	Reason string   `json:"reason"`
}

type Plan struct {
	Install  []Action `json:"install"`
	Remove   []Action `json:"remove"`
	Drift    []Action `json:"drift"`
	Retained []Action `json:"retained"`
	Blocked  []Action `json:"blocked"`
}

func valid(id model.ID) bool { return model.IsCanonical(id) }

func less(a, b model.ID) bool {
	if a.Kind != b.Kind {
		if a.Kind == model.Tap {
			return false
		}
		if b.Kind == model.Tap {
			return true
		}
		return a.Kind < b.Kind
	}
	return a.Name < b.Name
}
func ids(m map[model.ID]bool) []model.ID {
	a := make([]model.ID, 0, len(m))
	for id := range m {
		a = append(a, id)
	}
	sort.Slice(a, func(i, j int) bool { return less(a[i], a[j]) })
	return a
}
func set(a []model.ID) map[model.ID]bool {
	m := map[model.ID]bool{}
	for _, id := range a {
		m[id] = true
	}
	return m
}
func enabled(in Input, k model.Kind) bool {
	if in.Enabled != nil {
		return in.Enabled[k]
	}
	return k == model.Formula || k == model.Cask || k == model.Tap
}

// Build protects the installed transitive closure of every retained root.
// Remove targets bypass ownership only. They cannot override other protections.
func Build(in Input) (Plan, error) {
	var out Plan
	pkgs := map[model.ID]model.Package{}
	for _, p := range in.Snapshot.Packages {
		if !valid(p.ID) {
			return out, fmt.Errorf("invalid installed ID: %+v", p.ID)
		}
		if _, ok := pkgs[p.ID]; ok {
			return out, fmt.Errorf("duplicate installed ID: %+v", p.ID)
		}
		for _, d := range p.Dependencies {
			if !valid(d) {
				return out, fmt.Errorf("invalid dependency of %+v: %+v", p.ID, d)
			}
		}
		pkgs[p.ID] = p
	}
	for _, list := range [][]model.ID{in.Desired, in.Protected, in.Managed, in.Remove, in.Snapshot.ImplicitRoots} {
		for _, id := range list {
			if !valid(id) {
				return out, fmt.Errorf("invalid input ID: %+v", id)
			}
		}
	}
	desired, protect, managed, explicit := set(in.Desired), set(append(append([]model.ID(nil), in.Protected...), in.Snapshot.ImplicitRoots...)), set(in.Managed), set(in.Remove)
	installIDs := ids(desired)
	sort.SliceStable(installIDs, func(i, j int) bool {
		return installIDs[i].Kind == model.Tap && installIDs[j].Kind != model.Tap
	})
	for _, id := range installIDs {
		if _, ok := pkgs[id]; !ok && enabled(in, id.Kind) && !explicit[id] {
			out.Install = append(out.Install, Action{id, "desired and missing"})
		}
	}
	installed := map[model.ID]bool{}
	for id := range pkgs {
		installed[id] = true
	}
	// Establish the known closure of manifest and protected roots before
	// classifying drift. A source tap is needed even when its root is missing.
	required := map[model.ID]string{}
	roots := map[model.ID]bool{}
	for id := range desired {
		roots[id] = true
	}
	for id := range protect {
		roots[id] = true
	}
	closureQueue := ids(roots)
	for _, id := range closureQueue {
		if desired[id] {
			required[id] = "desired"
		} else {
			required[id] = "protected"
		}
	}
	for len(closureQueue) > 0 {
		id := closureQueue[0]
		closureQueue = closureQueue[1:]
		deps := append([]model.ID(nil), pkgs[id].Dependencies...)
		if tap, ok := sourceTap(id); ok {
			deps = append(deps, tap)
		}
		sort.Slice(deps, func(i, j int) bool { return less(deps[i], deps[j]) })
		for _, d := range deps {
			if _, ok := required[d]; ok {
				continue
			}
			required[d] = "required by " + id.Name
			closureQueue = append(closureQueue, d)
		}
	}
	retained := map[model.ID]string{}
	candidates := map[model.ID]bool{}
	for _, id := range ids(installed) {
		p := pkgs[id]
		switch {
		case desired[id]:
			retained[id] = "desired"
		case protect[id]:
			retained[id] = "protected"
		case required[id] != "":
			retained[id] = required[id]
		case !enabled(in, id.Kind):
			retained[id] = "management disabled"
		case p.Pinned != nil && *p.Pinned:
			retained[id] = "pinned"
		case (id.Kind == model.Formula || id.Kind == model.Cask) && p.Pinned == nil:
			retained[id] = "pin status unknown"
		case !explicit[id] && !managed[id] && !in.AllowDrift:
			retained[id] = "unmanaged drift"
		default:
			candidates[id] = true
		}
	}
	// Dependencies and their source taps of retained packages must remain.
	queue := make([]model.ID, 0, len(retained))
	for id := range retained {
		queue = append(queue, id)
	}
	sort.Slice(queue, func(i, j int) bool { return less(queue[i], queue[j]) })
	unknown := false
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		p := pkgs[id]
		if !p.DependenciesComplete && id.Kind != model.Tap {
			unknown = true
		}
		deps := append([]model.ID(nil), p.Dependencies...)
		if tap, ok := sourceTap(id); ok {
			deps = append(deps, tap)
		}
		sort.Slice(deps, func(i, j int) bool { return less(deps[i], deps[j]) })
		for _, d := range deps {
			if _, ok := pkgs[d]; !ok {
				continue
			}
			if _, ok := retained[d]; ok {
				continue
			}
			retained[d] = "required by " + id.Name
			delete(candidates, d)
			queue = append(queue, d)
		}
	}
	blocked := map[model.ID]string{}
	if !in.Snapshot.Verified || unknown {
		reason := "retained package dependencies unknown"
		if !in.Snapshot.Verified {
			reason = "inventory not independently verified"
		}
		for id := range candidates {
			blocked[id] = reason
			delete(candidates, id)
		}
	}
	// Unknown edges among deletion candidates could hide ordering or retained
	// dependencies if deletion fails. Keep the package and conservatively block
	// other removals until its dependencies are known.
	for id := range candidates {
		if id.Kind != model.Tap && !pkgs[id].DependenciesComplete {
			for d := range candidates {
				blocked[d] = "candidate dependencies unknown"
			}
			candidates = map[model.ID]bool{}
			break
		}
	}
	// Kahn ordering on edges from dependent to dependency.
	indegree := map[model.ID]int{}
	edges := map[model.ID]map[model.ID]bool{}
	for id := range candidates {
		indegree[id] = 0
	}
	for id := range candidates {
		ds := append([]model.ID(nil), pkgs[id].Dependencies...)
		if tap, ok := sourceTap(id); ok {
			ds = append(ds, tap)
		}
		edges[id] = map[model.ID]bool{}
		for _, d := range ds {
			if candidates[d] && !edges[id][d] {
				edges[id][d] = true
				indegree[d]++
			}
		}
	}
	for len(indegree) > 0 {
		ready := map[model.ID]bool{}
		for id, n := range indegree {
			if n == 0 {
				ready[id] = true
			}
		}
		if len(ready) == 0 {
			break
		}
		id := ids(ready)[0]
		out.Remove = append(out.Remove, Action{id, removalReason(id, explicit, managed)})
		delete(indegree, id)
		for d := range edges[id] {
			indegree[d]--
		}
	}
	for id := range indegree {
		blocked[id] = "dependency cycle or dependency of a cycle"
	}
	for _, id := range ids(installed) {
		if required[id] == "" && !managed[id] && !explicit[id] {
			out.Drift = append(out.Drift, Action{id, "installed outside managed roots"})
		}
		if reason, ok := retained[id]; ok {
			out.Retained = append(out.Retained, Action{id, reason})
		}
		if reason, ok := blocked[id]; ok {
			out.Blocked = append(out.Blocked, Action{id, reason})
		}
	}
	return out, nil
}

func removalReason(id model.ID, explicit, managed map[model.ID]bool) string {
	if explicit[id] {
		return "explicit removal"
	}
	if managed[id] {
		return "managed package no longer desired"
	}
	return "reviewed drift"
}

// Non-core qualified formula and cask names identify their source tap.
func sourceTap(id model.ID) (model.ID, bool) {
	if id.Kind != model.Formula && id.Kind != model.Cask {
		return model.ID{}, false
	}
	parts := strings.Split(id.Name, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return model.ID{}, false
	}
	return model.ID{Kind: model.Tap, Name: parts[0] + "/" + parts[1]}, true
}

// Clear plans removal of every installed core package in a disposable
// dedicated store, except packages protected by an active execution lease and
// packages whose dependency information cannot be established conservatively.
// Pins, ownership, claims, drift policy and disabled kinds do not preserve
// packages in a clearing store. Casks are never removed from a disposable
// store because their shared system artifacts cannot be isolated.
func Clear(s model.Snapshot, protected []model.ID) (Plan, error) {
	var out Plan
	pkgs := map[model.ID]model.Package{}
	for _, p := range s.Packages {
		if !valid(p.ID) {
			return out, fmt.Errorf("invalid installed ID: %+v", p.ID)
		}
		if _, ok := pkgs[p.ID]; ok {
			return out, fmt.Errorf("duplicate installed ID: %+v", p.ID)
		}
		for _, d := range p.Dependencies {
			if !valid(d) {
				return out, fmt.Errorf("invalid dependency of %+v: %+v", p.ID, d)
			}
		}
		pkgs[p.ID] = p
	}
	for _, id := range protected {
		if !valid(id) {
			return out, fmt.Errorf("invalid protected ID: %+v", id)
		}
	}
	protect := map[model.ID]bool{}
	for _, id := range protected {
		protect[id] = true
	}
	// Protect the full known dependency closure (including source taps) of
	// active leased roots. Incomplete metadata makes the closure uncertain.
	unknown := false
	queue := append([]model.ID(nil), protected...)
	seen := map[model.ID]bool{}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		p, ok := pkgs[id]
		if !ok {
			continue
		}
		if id.Kind != model.Tap && !p.DependenciesComplete {
			unknown = true
		}
		deps := append([]model.ID(nil), p.Dependencies...)
		if tap, ok := sourceTap(id); ok {
			deps = append(deps, tap)
		}
		for _, dep := range deps {
			if !protect[dep] {
				protect[dep] = true
				queue = append(queue, dep)
			}
		}
	}
	candidates := map[model.ID]bool{}
	for _, id := range ids(func() map[model.ID]bool {
		m := map[model.ID]bool{}
		for id := range pkgs {
			m[id] = true
		}
		return m
	}()) {
		if protect[id] {
			out.Retained = append(out.Retained, Action{id, "protected"})
			continue
		}
		if id.Kind == model.Cask {
			out.Retained = append(out.Retained, Action{id, "cask unsupported in disposable store"})
			continue
		}
		if id.Kind != model.Formula && id.Kind != model.Tap {
			out.Retained = append(out.Retained, Action{id, "unsupported kind"})
			continue
		}
		candidates[id] = true
	}
	blocked := map[model.ID]string{}
	if !s.Verified || unknown {
		reason := "retained package dependencies unknown"
		if !s.Verified {
			reason = "inventory not independently verified"
		}
		for id := range candidates {
			blocked[id] = reason
			delete(candidates, id)
		}
	}
	// Unknown edges among deletion candidates could hide ordering or retained
	// dependencies if deletion fails. Keep the package and block all removals.
	for id := range candidates {
		if id.Kind != model.Tap && !pkgs[id].DependenciesComplete {
			for d := range candidates {
				blocked[d] = "candidate dependencies unknown"
			}
			candidates = map[model.ID]bool{}
			break
		}
	}
	// Dependents before dependencies using known edges; cycles fall back to a
	// deterministic kind/name order so cleanup converges.
	indegree := map[model.ID]int{}
	edges := map[model.ID]map[model.ID]bool{}
	for id := range candidates {
		indegree[id] = 0
	}
	for id := range candidates {
		ds := append([]model.ID(nil), pkgs[id].Dependencies...)
		if tap, ok := sourceTap(id); ok {
			ds = append(ds, tap)
		}
		edges[id] = map[model.ID]bool{}
		for _, d := range ds {
			if candidates[d] && !edges[id][d] {
				edges[id][d] = true
				indegree[d]++
			}
		}
	}
	for len(indegree) > 0 {
		ready := map[model.ID]bool{}
		for id, n := range indegree {
			if n == 0 {
				ready[id] = true
			}
		}
		if len(ready) == 0 {
			break
		}
		id := ids(ready)[0]
		out.Remove = append(out.Remove, Action{id, "frmnt store cleanup"})
		delete(indegree, id)
		for d := range edges[id] {
			indegree[d]--
		}
	}
	if len(indegree) > 0 {
		remaining := map[model.ID]bool{}
		for id := range indegree {
			remaining[id] = true
		}
		for _, id := range ids(remaining) {
			out.Remove = append(out.Remove, Action{id, "frmnt store cleanup"})
		}
	}
	for _, id := range blockedIDs(blocked) {
		out.Blocked = append(out.Blocked, Action{id, blocked[id]})
	}
	return out, nil
}

func blockedIDs(m map[model.ID]string) []model.ID {
	out := make([]model.ID, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return less(out[i], out[j]) })
	return out
}
