package fleet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/store"
)

const (
	maxBatchStacks = 50
	keepBatches    = 20
	pollJob        = 500 * time.Millisecond
)

// Batch states.
const (
	BatchRunning   = "running"
	BatchSucceeded = "succeeded"
	BatchFailed    = "failed" // a job failed: the rest were not run
	BatchStopped   = "stopped"
)

// Item and service states.
const (
	ItemPending   = "pending"
	ItemRunning   = "running"
	ItemUpdated   = "updated"
	ItemSkipped   = "skipped" // with a reason: nothing was changed
	ItemFailed    = "failed"
	ItemNotRun    = "not run"
	serviceQueued = "queued"
)

// AvailableStack is a running stack that had updates when last checked.
type AvailableStack struct {
	HostID    string       `json:"host"`
	HostName  string       `json:"host_name"`
	Project   string       `json:"project"`
	Dir       string       `json:"dir"`
	Ingress   bool         `json:"ingress,omitempty"`
	CheckedAt time.Time    `json:"checked_at"`
	Services  []UpdateInfo `json:"services" doc:"those with something newer"`
}

// Batchable lists the services a batch takes: the image the tag points to has
// changed, and the service runs. A later tag is for a person to review.
func (a AvailableStack) Batchable() []UpdateInfo {
	var out []UpdateInfo
	for _, s := range a.Services {
		if s.CanUpdate() && s.Plan != "" {
			out = append(out, s)
		}
	}
	return out
}

// Available lists the stacks that had updates when last checked, from what the
// background check found: no registry is asked.
func (f *Fleet) Available(ctx context.Context) ([]AvailableStack, error) {
	hosts, err := f.Stacks(ctx)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	var out []AvailableStack
	for _, h := range hosts {
		for _, s := range h.Stacks {
			a, ok := f.avail[availKey(h.Host.ID, s.Dir, s.Project)]
			if !ok || now.Sub(a.at) >= staleAfter || a.count == 0 {
				continue
			}
			as := AvailableStack{HostID: h.Host.ID, HostName: h.Host.Name, Project: s.Project, Dir: s.Dir, Ingress: s.Ingress, CheckedAt: a.at}
			for _, u := range a.services {
				if u.CanUpdate() || u.NewTag != "" {
					as.Services = append(as.Services, u)
				}
			}
			out = append(out, as)
		}
	}
	return out, nil
}

// BatchService is one service of a batch.
type BatchService struct {
	Name   string `json:"name"`
	Image  string `json:"image"`
	Plan   string `json:"-"` // what was reviewed
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	Job    string `json:"job,omitempty" doc:"the job's id"`
}

// BatchItem is one stack of a batch.
type BatchItem struct {
	HostID   string         `json:"host"`
	HostName string         `json:"host_name"`
	Project  string         `json:"project"`
	Dir      string         `json:"dir"`
	Ingress  bool           `json:"ingress,omitempty"`
	Status   string         `json:"status"`
	Reason   string         `json:"reason,omitempty"`
	Services []BatchService `json:"services"`
}

// Batch is a run of updates over several stacks, one service at a time.
type Batch struct {
	ID      string      `json:"id"`
	Actor   string      `json:"actor"`
	Status  string      `json:"status"`
	Started time.Time   `json:"started"`
	Ended   *time.Time  `json:"ended,omitempty"`
	Items   []BatchItem `json:"items"`
}

type batches struct {
	mu   sync.Mutex
	list []*Batch // oldest first
}

func (b *Batch) clone() Batch {
	out := *b
	out.Items = make([]BatchItem, len(b.Items))
	for i, it := range b.Items {
		it.Services = slices.Clone(it.Services)
		out.Items[i] = it
	}
	return out
}

// Batches lists the batches this server has run since it started, newest first.
func (f *Fleet) Batches() []Batch {
	f.batch.mu.Lock()
	defer f.batch.mu.Unlock()
	out := make([]Batch, 0, len(f.batch.list))
	for _, b := range slices.Backward(f.batch.list) {
		out = append(out, b.clone())
	}
	return out
}

// BatchByID returns one batch.
func (f *Fleet) BatchByID(id string) (Batch, bool) {
	f.batch.mu.Lock()
	defer f.batch.mu.Unlock()
	for _, b := range f.batch.list {
		if b.ID == id {
			return b.clone(), true
		}
	}
	return Batch{}, false
}

// edit changes a batch under its lock.
func (f *Fleet) edit(change func()) {
	f.batch.mu.Lock()
	defer f.batch.mu.Unlock()
	change()
}

// StartBatch updates the services of the stacks that had an image update when
// last checked, one stack and one service at a time, the stacks marked as
// ingress last. What runs is what was listed: if the image a tag points to has
// changed since the check, that service is skipped. A stack that differs from
// its files, or uses variables that are not set, is skipped. If an update fails,
// or does not become healthy and is put back, the batch stops and the rest are
// not run. onJob is told of each job started.
func (f *Fleet) StartBatch(ctx context.Context, actor string, refs []FileRef, onJob func(store.Job)) (Batch, error) {
	if len(refs) == 0 || len(refs) > maxBatchStacks {
		return Batch{}, fmt.Errorf("%w: choose between 1 and %d stacks", ErrInvalid, maxBatchStacks)
	}
	available, err := f.Available(ctx)
	if err != nil {
		return Batch{}, err
	}
	b := &Batch{Actor: actor, Status: BatchRunning, Started: time.Now()}
	for _, ref := range refs {
		i := slices.IndexFunc(available, func(a AvailableStack) bool {
			return a.HostID == ref.HostID && a.Dir == ref.Dir && a.Project == ref.Project
		})
		if i < 0 {
			return Batch{}, fmt.Errorf("%w: %s has no update from the last check: check it first", ErrInvalid, ref.Project)
		}
		if slices.ContainsFunc(b.Items, func(it BatchItem) bool {
			return it.HostID == ref.HostID && it.Dir == ref.Dir && it.Project == ref.Project
		}) {
			return Batch{}, fmt.Errorf("%w: %s is chosen twice", ErrInvalid, ref.Project)
		}
		a := available[i]
		item := BatchItem{HostID: a.HostID, HostName: a.HostName, Project: a.Project, Dir: a.Dir, Ingress: a.Ingress, Status: ItemPending}
		for _, u := range a.Batchable() {
			item.Services = append(item.Services, BatchService{Name: u.Service, Image: u.Image, Plan: u.Plan, Status: serviceQueued})
		}
		if len(item.Services) == 0 {
			return Batch{}, fmt.Errorf("%w: %s has only a later tag, which is updated by itself, not in a batch", ErrInvalid, a.Project)
		}
		b.Items = append(b.Items, item)
	}
	ingressLast(b.Items)
	id, err := newID()
	if err != nil {
		return Batch{}, err
	}
	b.ID = id
	f.batch.mu.Lock()
	for _, other := range f.batch.list {
		if other.Status == BatchRunning {
			f.batch.mu.Unlock()
			return Batch{}, ErrBusy
		}
	}
	f.batch.list = append(f.batch.list, b)
	if len(f.batch.list) > keepBatches {
		f.batch.list = f.batch.list[len(f.batch.list)-keepBatches:]
	}
	first := b.clone()
	f.batch.mu.Unlock()
	f.wg.Go(func() { f.runBatch(b, onJob) })
	return first, nil
}

// ingressLast puts the stacks marked as ingress after the others, each group in
// the order it was chosen.
func ingressLast(items []BatchItem) {
	slices.SortStableFunc(items, func(x, y BatchItem) int {
		switch {
		case x.Ingress == y.Ingress:
			return 0
		case x.Ingress:
			return 1
		}
		return -1
	})
}

func (f *Fleet) runBatch(b *Batch, onJob func(store.Job)) {
	finish := func(status string) {
		f.edit(func() {
			now := time.Now()
			b.Status, b.Ended = status, &now
		})
	}
	for i := range b.Items {
		stop, interrupted := f.runItem(b, i, onJob)
		switch {
		case interrupted:
			f.notRun(b, i+1, "the server was stopped")
			finish(BatchStopped)
			return
		case stop:
			f.notRun(b, i+1, "an earlier update failed")
			finish(BatchFailed)
			return
		}
	}
	finish(BatchSucceeded)
}

// notRun marks the items from index from on.
func (f *Fleet) notRun(b *Batch, from int, why string) {
	f.edit(func() {
		for i := from; i < len(b.Items); i++ {
			b.Items[i].Status, b.Items[i].Reason = ItemNotRun, why
			for j := range b.Items[i].Services {
				b.Items[i].Services[j].Status = ItemNotRun
			}
		}
	})
}

func (f *Fleet) setItem(b *Batch, i int, status, reason string) {
	f.edit(func() { b.Items[i].Status, b.Items[i].Reason = status, reason })
}

func (f *Fleet) setService(b *Batch, i, j int, status, reason, job string) {
	f.edit(func() {
		s := &b.Items[i].Services[j]
		s.Status, s.Reason = status, reason
		if job != "" {
			s.Job = job
		}
	})
}

// skipFrom marks the services of an item from index from as skipped.
func (f *Fleet) skipFrom(b *Batch, i, from int, why string) {
	for j := from; j < len(b.Items[i].Services); j++ {
		f.setService(b, i, j, ItemSkipped, why, "")
	}
}

// runItem updates the services of one stack. stop is set if an update failed.
func (f *Fleet) runItem(b *Batch, i int, onJob func(store.Job)) (stop, interrupted bool) {
	f.batch.mu.Lock()
	item := b.Items[i]
	f.batch.mu.Unlock()
	ref := FileRef{HostID: item.HostID, Project: item.Project, Dir: item.Dir}
	f.setItem(b, i, ItemRunning, "")
	for j, svc := range item.Services {
		if f.base.Err() != nil {
			return false, true
		}
		// Ask again: the plan names the image as it is now.
		now, err := f.CheckUpdates(f.base, ref)
		if err != nil {
			f.skipFrom(b, i, j, "could not check the stack: "+err.Error())
			f.settle(b, i)
			return false, false
		}
		k := slices.IndexFunc(now.Services, func(u UpdateInfo) bool { return u.Service == svc.Name })
		switch {
		case k < 0 || !now.Services[k].CanUpdate() || now.Services[k].Plan != svc.Plan:
			f.setService(b, i, j, ItemSkipped, "the image changed since it was listed: check again", "")
			continue
		}
		job, err := f.Update(f.base, JobRequest{
			HostID: ref.HostID, Project: ref.Project, Dir: ref.Dir, Service: svc.Name, Actor: b.Actor, Plan: svc.Plan,
		})
		switch {
		case errors.Is(err, ErrConfirm):
			f.skipFrom(b, i, j, "the stack differs from its files, or uses variables that are not set: update it by hand")
			f.settle(b, i)
			return false, false
		case errors.Is(err, ErrBusy):
			f.setService(b, i, j, ItemFailed, "a job is running on the stack", "")
			f.skipFrom(b, i, j+1, "an earlier service failed")
			f.settle(b, i)
			return true, false
		case err != nil:
			f.setService(b, i, j, ItemSkipped, err.Error(), "")
			continue
		}
		if onJob != nil {
			onJob(job)
		}
		f.setService(b, i, j, ItemRunning, "", job.ID)
		done, ok := f.waitJob(job.ID)
		if !ok {
			return false, true
		}
		if done.Status != store.JobSucceeded {
			f.setService(b, i, j, ItemFailed, jobFailure(done), job.ID)
			f.skipFrom(b, i, j+1, "an earlier service failed")
			f.settle(b, i)
			return true, false
		}
		f.setService(b, i, j, ItemUpdated, "", job.ID)
	}
	f.settle(b, i)
	return false, false
}

// settle sets an item's state from its services once they are done: updated if
// any was, failed if one failed, otherwise skipped, with the first reason.
func (f *Fleet) settle(b *Batch, i int) {
	f.edit(func() {
		it := &b.Items[i]
		status, reason := ItemSkipped, ""
		for _, s := range it.Services {
			switch {
			case s.Status == ItemFailed:
				status = ItemFailed
			case s.Status == ItemUpdated && status != ItemFailed:
				status = ItemUpdated
			case s.Status == ItemSkipped && reason == "":
				reason = s.Reason
			}
		}
		if status == ItemSkipped {
			it.Reason = reason
		}
		it.Status = status
	})
}

func jobFailure(j store.Job) string {
	switch {
	case j.Error != "":
		return j.Error
	case j.Status == store.JobLost:
		return "the job was lost"
	}
	return "the update failed or was not healthy, and was put back: see the job"
}

// waitJob waits for a job to end. ok is false if the server is stopping.
func (f *Fleet) waitJob(id string) (store.Job, bool) {
	for {
		j, err := f.db.Job(context.WithoutCancel(f.base), id)
		if err == nil && j.Status != store.JobRunning {
			return j, true
		}
		select {
		case <-f.base.Done():
			return j, false
		case <-time.After(pollJob):
		}
	}
}
