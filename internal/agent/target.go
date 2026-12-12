package agent

import (
	"context"
	"io"
)

// A Target applies releases of one project's components to the live
// system (ADR 0001, section 4). The engine owns everything that is the
// same for compose and files projects (lock, journal, hooks, budgets,
// rollback policy, recovery); a target owns only what touches docker or
// the filesystem. Every method may be called again after a crash, so all
// of them are idempotent with respect to the live system.
type Target interface {
	// Kind is KindImages or KindFiles.
	Kind() Kind

	// Want maps a request's refs to the release each component should
	// run. It has no side effects: a bad request is refused before the
	// lock is taken.
	Want(req *Request) (Releases, error)
	// Receive stores the request's payload (a compose file, artifacts),
	// with the lock held and before the journal is written.
	Receive(req *Request) error

	// Stage turns the wanted releases into a plan without changing
	// anything live. Compose: pull, pin each tag to its digest, include
	// the compose file as a component. Files: check that the releases are
	// stored and intact, that the target dirs are writable and the unit is
	// loaded, then reconcile (drift adoption, which may set a component's
	// From). Components already running their To are left out.
	Stage(ctx context.Context, committed Releases, want Releases) (Plan, error)

	// PreSwapName is the name of the container PreSwap will use, or "" if
	// the plan doesn't run it. The engine records it before PreSwap runs.
	PreSwapName(p Plan) string
	// PreSwap runs the pre_swap hook in the new release.
	PreSwap(ctx context.Context, p Plan, name string) error

	// Apply makes the live system run p's To releases. It may stop
	// part-way: on error, cancellation, or a crash.
	Apply(ctx context.Context, p Plan) error
	// Healthy waits until the named components, running the releases in
	// live, are up and pass their checks (compose healthchecks; unit
	// settle and check:), within health_timeout.
	Healthy(ctx context.Context, live Releases, names []string) error
	// Revert makes the live system run p's From releases again, whatever
	// state Apply left it in. Every change in p has a From. It doesn't
	// check health; the engine calls Healthy afterwards.
	Revert(ctx context.Context, p Plan) error

	// Abandon cleans up what an interrupted step leaves outside the live
	// system: a pre_swap container, install temp files next to a target.
	Abandon(ctx context.Context, j *Journal) error
	// Prune deletes stored releases (compose files, blobs, stale temp
	// files) that aren't in keep.
	Prune(keep map[string][]Release) error
}

// Plan is an operation's changes: one entry per component that changes,
// in the project's order.
type Plan struct {
	Changes []Change
	// Adopt is what staging found on disk that the state didn't record
	// (files drift); it becomes the components' current release whatever
	// the outcome.
	Adopt Releases
	// Base is the committed releases the plan was made from (not
	// persisted: while a journal is open, committed state doesn't change).
	Base Releases
}

// overlay returns Base with each change's release, as pick chooses it,
// laid over it (a nil pick leaves the component out).
func (p Plan) overlay(pick func(Change) *Release) Releases {
	out := Releases{}
	for k, v := range p.Base {
		out[k] = v
	}
	for k, v := range p.Adopt {
		out[k] = v
	}
	for _, c := range p.Changes {
		if r := pick(c); r != nil {
			out[c.Component] = *r
		} else {
			delete(out, c.Component)
		}
	}
	return out
}

// to is every component's release once the plan is applied.
func (p Plan) to() Releases {
	return p.overlay(func(c Change) *Release { return &c.To })
}

// from is every component's release once the plan is reverted.
func (p Plan) from() Releases {
	return p.overlay(func(c Change) *Release { return c.From })
}

// names lists the plan's components.
func (p Plan) names() []string {
	out := make([]string, len(p.Changes))
	for i, c := range p.Changes {
		out[i] = c.Component
	}
	return out
}

// change returns the plan's change of a component, if it has one.
func (p Plan) change(component string) (Change, bool) {
	for _, c := range p.Changes {
		if c.Component == component {
			return c, true
		}
	}
	return Change{}, false
}

// split separates the changes that can be reverted from those with no
// From (first deploys), which can't.
func (p Plan) split() (back Plan, stranded []string) {
	back = Plan{Adopt: p.Adopt, Base: p.Base}
	for _, c := range p.Changes {
		if c.From == nil {
			stranded = append(stranded, c.Component)
			continue
		}
		back.Changes = append(back.Changes, c)
	}
	return back, stranded
}

// Request is one operation asked of the agent. The deploy CLI and (later)
// the protocol's manifest both build one and hand it to Agent.Do.
type Request struct {
	// ID identifies the request (the build host's run id); one is made
	// up if empty.
	ID        string
	Operation Operation
	Project   string
	// Images are image refs (repo:tag or repo@sha256:...) for a compose
	// project; Files are name@sha256:<hex> refs for a files project.
	Images []string
	Files  []string
	// Revision is what the files were built from (files projects).
	Revision string
	// Compose, if not nil, is the compose file that goes with the images.
	Compose []byte
	// Spec, if not nil, is the release's spec (see Spec).
	Spec []byte
	// Artifacts, if not nil, is a tar of the files being deployed. Files
	// already in the agent's store needn't be in it.
	Artifacts io.Reader
}
