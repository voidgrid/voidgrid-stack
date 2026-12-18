package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/rules"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// Limits on a waiver.
const (
	MaxReason  = 500
	maxWaiver  = 5 * 365 * 24 * time.Hour
	refreshing = time.Minute
)

// Rules returns every rule.
func (f *Fleet) Rules(ctx context.Context) ([]rules.Rule, error) { return f.db.Rules(ctx) }

// SaveRule creates a rule or replaces the one with its ID. A rule that cannot
// be used is refused. The hosts check their stacks against it from now on.
func (f *Fleet) SaveRule(ctx context.Context, r rules.Rule) error {
	if err := rules.Validate(r); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, strings.TrimPrefix(err.Error(), rules.ErrInvalid.Error()+": "))
	}
	if err := f.db.PutRule(ctx, r); err != nil {
		return err
	}
	f.refresh()
	return nil
}

// RemoveRule deletes a rule, and the waivers that named it.
func (f *Fleet) RemoveRule(ctx context.Context, id string) error {
	if err := f.db.DeleteRule(ctx, id); err != nil {
		return err
	}
	f.refresh()
	return nil
}

// RestoreRules sets the rules that came with the program back to what they were.
func (f *Fleet) RestoreRules(ctx context.Context) error {
	if err := f.db.RestoreRules(ctx, rules.Defaults()); err != nil {
		return err
	}
	f.refresh()
	return nil
}

// refresh has every host check its stacks again, so a change to the rules shows
// without waiting for the next listing.
func (f *Fleet) refresh() {
	f.wg.Go(func() {
		ctx, cancel := context.WithTimeout(f.base, refreshing*2)
		defer cancel()
		f.ListAll(ctx)
	})
}

// applyWaivers splits a stack's findings into those that stand and those a
// waiver covers, and gives each its rule's title. A waiver that has expired
// covers nothing.
func applyWaivers(s stacks.Stack, titles map[string]string, waivers []store.Waiver, now time.Time) ([]stacks.Finding, []stacks.Waived) {
	var stand []stacks.Finding
	var waived []stacks.Waived
	for _, fd := range s.Findings {
		fd.Title = titles[fd.Rule]
		if w, ok := covering(waivers, s, fd, now); ok {
			waived = append(waived, stacks.Waived{
				Finding: fd, WaiverID: w.ID, Reason: w.Reason, Actor: w.Actor, WaivedAt: w.CreatedAt, ExpiresAt: expiry(w),
			})
			continue
		}
		stand = append(stand, fd)
	}
	return stand, waived
}

func expiry(w store.Waiver) *time.Time {
	if w.ExpiresAt.IsZero() {
		return nil
	}
	t := w.ExpiresAt
	return &t
}

// covering finds the waiver in force for the finding: one for the whole stack,
// or for the finding's service.
func covering(waivers []store.Waiver, s stacks.Stack, fd stacks.Finding, now time.Time) (store.Waiver, bool) {
	for _, w := range waivers {
		if w.Dir == s.Dir && w.Project == s.Project && w.Rule == fd.Rule && !w.Expired(now) && (w.Service == "" || w.Service == fd.Subject) {
			return w, true
		}
	}
	return store.Waiver{}, false
}

// Waiver states.
const (
	WaiverActive    = "active"    // it covers a finding that is there
	WaiverExpired   = "expired"   // its date has passed
	WaiverUnmatched = "unmatched" // nothing it covers is found now
)

// WaiverView is a waiver and whether it still does anything.
type WaiverView struct {
	store.Waiver
	Title  string
	Status string
}

// WaiverRequest says which finding to waive and why.
type WaiverRequest struct {
	HostID  string
	Project string
	Dir     string
	Rule    string
	Service string // empty for the whole stack
	Reason  string
	Expires time.Time // zero for never
	Actor   string
}

// Waive records that the rule is broken on purpose in the stack, or in one of
// its services. Waiving again changes the reason or the date.
func (f *Fleet) Waive(ctx context.Context, req WaiverRequest) (store.Waiver, error) {
	req.Reason = strings.TrimSpace(req.Reason)
	switch {
	case req.Reason == "" || len([]rune(req.Reason)) > MaxReason:
		return store.Waiver{}, fmt.Errorf("%w: give a reason, up to %d characters", ErrInvalid, MaxReason)
	case !req.Expires.IsZero() && (!req.Expires.After(time.Now()) || req.Expires.After(time.Now().Add(maxWaiver))):
		return store.Waiver{}, fmt.Errorf("%w: the date must be in the future, and within five years", ErrInvalid)
	}
	st, err := f.stack(ctx, req.HostID, req.Dir, req.Project)
	if err != nil {
		return store.Waiver{}, err
	}
	if req.Service != "" && !slices.ContainsFunc(st.Service, func(s stacks.Service) bool { return s.Name == req.Service && !s.Orphan }) {
		return store.Waiver{}, fmt.Errorf("%w: the stack has no service %q", ErrInvalid, req.Service)
	}
	id, err := newID()
	if err != nil {
		return store.Waiver{}, err
	}
	w := store.Waiver{
		ID: id, HostID: req.HostID, Dir: req.Dir, Project: req.Project, Rule: req.Rule, Service: req.Service,
		Reason: req.Reason, Actor: req.Actor, CreatedAt: time.Now(), ExpiresAt: req.Expires,
	}
	if err := f.db.AddWaiver(ctx, w); errors.Is(err, store.ErrNotFound) {
		return store.Waiver{}, fmt.Errorf("%w: there is no rule %q", ErrInvalid, req.Rule)
	} else if err != nil {
		return store.Waiver{}, err
	}
	return f.db.Waiver(ctx, id)
}

// Unwaive removes a waiver, and returns it.
func (f *Fleet) Unwaive(ctx context.Context, id string) (store.Waiver, error) {
	w, err := f.db.Waiver(ctx, id)
	if err != nil {
		return w, err
	}
	return w, f.db.DeleteWaiver(ctx, id)
}

// stack is the last listing of one stack.
func (f *Fleet) stack(ctx context.Context, hostID, dir, project string) (stacks.Stack, error) {
	if _, err := f.db.Host(ctx, hostID); errors.Is(err, store.ErrNotFound) {
		return stacks.Stack{}, ErrNoHost
	} else if err != nil {
		return stacks.Stack{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.listed[hostID].stacks {
		if s.Dir == dir && s.Project == project {
			return s, nil
		}
	}
	return stacks.Stack{}, ErrNoStack
}

// WaiversOf lists the waivers of one stack, and for each whether it still
// covers something.
func (f *Fleet) WaiversOf(ctx context.Context, hostID, dir, project string) ([]WaiverView, error) {
	all, err := f.db.Waivers(ctx, hostID)
	if err != nil {
		return nil, err
	}
	ruleSet, err := f.db.Rules(ctx)
	if err != nil {
		return nil, err
	}
	titles := map[string]string{}
	for _, r := range ruleSet {
		titles[r.ID] = r.Title
	}
	st, _ := f.stack(ctx, hostID, dir, project) // not found: nothing matches
	now := time.Now()
	var out []WaiverView
	for _, w := range all {
		if w.Dir != dir || w.Project != project {
			continue
		}
		v := WaiverView{Waiver: w, Title: titles[w.Rule], Status: WaiverUnmatched}
		for _, fd := range st.Findings {
			if fd.Rule == w.Rule && (w.Service == "" || w.Service == fd.Subject) {
				v.Status = WaiverActive
			}
		}
		if w.Expired(now) {
			v.Status = WaiverExpired
		}
		out = append(out, v)
	}
	return out, nil
}
