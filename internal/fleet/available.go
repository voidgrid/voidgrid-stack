package fleet

import (
	"context"
	"log/slog"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

const (
	// checkEvery is how often every running stack's images are checked for
	// updates in the background: registries are asked now and then, never when a
	// page is drawn.
	checkEvery = 6 * time.Hour
	// firstCheck waits for the first listing, and spreads a restart's load.
	firstCheck = 2 * time.Minute
	// staleAfter is how long a result is shown without a newer one.
	staleAfter = 24 * time.Hour
	// between spaces the stacks out, which are asked one at a time.
	between = 2 * time.Second
)

// availability is what the last check of a stack found. Like the stacks, it is
// memory only: the registries hold the truth and it is asked again.
type availability struct {
	count    int
	services []UpdateInfo
	at       time.Time
}

func availKey(hostID, dir, project string) string { return hostID + "\x00" + dir + "\x00" + project }

// countAvailable is the services with something newer: another image for the
// tag, or a later tag.
func countAvailable(u Updates) int {
	n := 0
	for _, s := range u.Services {
		if s.CanUpdate() || s.NewTag != "" {
			n++
		}
	}
	return n
}

func (f *Fleet) noteUpdates(ref FileRef, u Updates) {
	f.mu.Lock()
	f.avail[availKey(ref.HostID, ref.Dir, ref.Project)] = availability{count: countAvailable(u), services: u.Services, at: time.Now()}
	f.mu.Unlock()
}

// forgetUpdates drops what is known of a stack whose images are about to change.
func (f *Fleet) forgetUpdates(hostID, dir, project string) {
	f.mu.Lock()
	delete(f.avail, availKey(hostID, dir, project))
	f.mu.Unlock()
}

// recheck asks again about one stack, in the background.
func (f *Fleet) recheck(ref FileRef) {
	f.wg.Go(func() {
		if _, err := f.CheckUpdates(f.base, ref); err != nil && f.base.Err() == nil {
			slog.Debug("check a stack for updates", "stack", ref.Project, "err", err)
		}
	})
}

// RefreshUpdates checks the images of every running stack on every online host,
// one stack at a time.
func (f *Fleet) RefreshUpdates(ctx context.Context) {
	hosts, err := f.db.Hosts(ctx)
	if err != nil {
		return
	}
	for _, h := range hosts {
		if !Online(h) {
			continue
		}
		f.mu.Lock()
		list := append([]stacks.Stack(nil), f.listed[h.ID].stacks...)
		f.mu.Unlock()
		for _, s := range list {
			if s.State() == stacks.StateDown || s.Error != "" {
				continue
			}
			if _, err := f.CheckUpdates(ctx, FileRef{HostID: h.ID, Project: s.Project, Dir: s.Dir}); err != nil && ctx.Err() == nil {
				slog.Debug("check a stack for updates", "host", h.Name, "stack", s.Project, "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(between):
			}
		}
	}
}

// refreshLoop checks for updates now and then until ctx ends.
func (f *Fleet) refreshLoop(ctx context.Context) {
	wait := firstCheck
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		f.RefreshUpdates(ctx)
		wait = checkEvery
	}
}

// availableFor is how many services of the stack have an update, if it was
// checked lately.
func availableFor(m map[string]availability, h store.Host, s stacks.Stack, now time.Time) int {
	if a, ok := m[availKey(h.ID, s.Dir, s.Project)]; ok && now.Sub(a.at) < staleAfter {
		return a.count
	}
	return 0
}
