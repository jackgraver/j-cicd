package agent

import (
	"sort"
	"strings"
	"time"
)

// Migration from the v1 state file (ADR 0001, section 8). v1 is read in
// memory on load; v2 is written by the next locked write, which first
// keeps the v1 file as <project>.json.v1. simple-track and mini-bot are
// live on v1, and their state files are the only record of their rollback
// targets, so everything a rollback needs carries over.

// v1State is the v1 state file: per service (or file), the current and
// previous release and a display string for the last attempt.
type v1State struct {
	Services map[string]*v1Service `json:"services"`
	Compose  *v1Compose            `json:"compose,omitempty"`
}

// v1Compose is the compose file in use and the one before it, by bare
// hex sha256 ("" for the configured file).
type v1Compose struct {
	Current      string    `json:"current,omitempty"`
	Previous     string    `json:"previous,omitempty"`
	CurrentSince time.Time `json:"current_since,omitzero"`
}

// v1Service is one service or file. Images are repo@sha256:..., files
// sha256:<hex>; the tags are the revisions they were deployed as.
type v1Service struct {
	Repository   string    `json:"repository,omitempty"`
	Current      string    `json:"current,omitempty"`
	CurrentTag   string    `json:"current_tag,omitempty"`
	CurrentSince time.Time `json:"current_since,omitzero"`
	Previous     string    `json:"previous,omitempty"`
	PreviousTag  string    `json:"previous_tag,omitempty"`
	LastAttempt  string    `json:"last_attempt,omitempty"`
	LastDeploy   time.Time `json:"last_deploy,omitzero"`
	LastResult   string    `json:"last_result,omitempty"`
}

// since is when Current was deployed. v1 state written before
// current_since existed falls back to the last deploy attempt.
func (ss *v1Service) since() time.Time {
	if !ss.CurrentSince.IsZero() {
		return ss.CurrentSince
	}
	return ss.LastDeploy
}

// v1UntrackedTag is the tag v1 gave a file found on disk rather than
// installed; v2 records that as OriginAdopted.
const v1UntrackedTag = "untracked"

// v1Outcomes maps v1's last_result strings to outcomes.
var v1Outcomes = map[string]Outcome{
	"healthy":                 OutcomeCommitted,
	"failed, rolled back":     OutcomeRolledBack,
	"failed, rollback failed": OutcomeRollbackFailed,
	"failed, no previous release to roll back to": OutcomeFailedInPlace,
	"failed to pull, nothing changed":             OutcomeAborted,
	"pre_deploy failed, nothing changed":          OutcomeAborted,
	"pre_swap failed, nothing changed":            OutcomeAborted,
	"artifacts not received, nothing changed":     OutcomeAborted,
	"preflight failed, nothing changed":           OutcomeAborted,
	"install failed, nothing changed":             OutcomeAborted,
}

func v1Release(ref, tag string, since time.Time) *Release {
	if ref == "" {
		return nil
	}
	r := &Release{Ref: ref, Tag: tag, Since: since, Origin: OriginDeployed}
	if tag == v1UntrackedTag {
		r.Tag, r.Origin = "", OriginAdopted
	}
	return r
}

func v1ComposeRef(hash string) string {
	if hash == "" {
		return ""
	}
	return "sha256:" + hash
}

// migrateV1 converts v1 state to v2. last_change is inferred once, by
// the rule v1's rollback used: the components whose current release has
// the latest since() are what the last deploy changed (and the compose
// file too when its current_since equals that), so the first rollback
// after the upgrade does exactly what it would have done before it.
func migrateV1(v1 *v1State) *State {
	st := newState()
	names := make([]string, 0, len(v1.Services))
	for name := range v1.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	var latest time.Time
	for _, name := range names {
		ss := v1.Services[name]
		if ss == nil || ss.Current == "" {
			continue
		}
		st.Components[name] = &Component{
			Current:  v1Release(ss.Current, ss.CurrentTag, ss.since()),
			Previous: v1Release(ss.Previous, ss.PreviousTag, time.Time{}),
		}
		if ss.since().After(latest) {
			latest = ss.since()
		}
	}
	if c := v1.Compose; c != nil {
		st.Components[ComposeComponent] = &Component{
			Current:  &Release{Ref: v1ComposeRef(c.Current), Since: c.CurrentSince, Origin: OriginDeployed},
			Previous: &Release{Ref: v1ComposeRef(c.Previous)},
		}
	}

	if !latest.IsZero() {
		lc := &ChangeRecord{Operation: OpDeploy, Finished: latest}
		for _, name := range names {
			ss := v1.Services[name]
			if ss == nil || ss.Current == "" || !ss.since().Equal(latest) {
				continue
			}
			comp := st.Components[name]
			ch := Change{Component: name, To: comp.Current.bare()}
			if comp.Previous != nil {
				p := comp.Previous.bare()
				ch.From = &p
			}
			lc.Changes = append(lc.Changes, ch)
		}
		if c := v1.Compose; c != nil && c.CurrentSince.Equal(latest) {
			comp := st.Components[ComposeComponent]
			p := comp.Previous.bare()
			lc.Changes = append(lc.Changes, Change{Component: ComposeComponent, From: &p, To: comp.Current.bare()})
		}
		st.LastChange = lc
	}

	// last: from the last_result of the most recently attempted component.
	var lastAt time.Time
	var last *v1Service
	for _, name := range names {
		if ss := v1.Services[name]; ss != nil && ss.LastResult != "" && ss.LastDeploy.After(lastAt) {
			lastAt, last = ss.LastDeploy, ss
		}
	}
	if last != nil {
		outcome, ok := v1Outcomes[last.LastResult]
		if !ok {
			outcome = OutcomeAborted
			if strings.HasPrefix(last.LastResult, "failed") {
				outcome = OutcomeRolledBack
			}
		}
		r := &Result{Operation: OpDeploy, Outcome: outcome, Finished: lastAt, Migrated: true}
		if !outcome.OK() {
			r.Error = "v1 last_result: " + last.LastResult
		}
		for _, name := range names {
			if ss := v1.Services[name]; ss != nil && ss.LastDeploy.Equal(lastAt) && ss.LastAttempt != "" {
				r.Components = append(r.Components, ComponentResult{Name: name, To: &Release{Ref: ss.LastAttempt}})
			}
		}
		st.Last = r
	}
	return st
}
