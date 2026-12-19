package fleet

import (
	"context"
	"fmt"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// UpdateInfo is what the registry has for a service's image.
type UpdateInfo struct {
	Service      string `json:"service"`
	Image        string `json:"image" doc:"as the stack's files give it"`
	Status       string `json:"status" doc:"current, digest (the registry has another image for the tag), pulled (the host has a newer image than the container runs), skipped or unknown"`
	Why          string `json:"why,omitempty" doc:"for skipped and unknown, and for a newer tag that cannot be taken"`
	RemoteDigest string `json:"remote_digest,omitempty"`
	LocalDigest  string `json:"local_digest,omitempty"`
	NewTag       string `json:"new_tag,omitempty" doc:"a later version of the tag, written the same way"`
	MajorJump    bool   `json:"major_jump,omitempty" doc:"the first part of the version changes"`
	TagFile      string `json:"tag_file,omitempty" doc:"the compose file whose image line an update to the new tag edits; empty when that cannot be done safely"`
	Plan         string `json:"plan,omitempty" doc:"names an update of the image the tag points to; an update must carry it"`
	TagPlan      string `json:"tag_plan,omitempty" doc:"names an update to the new tag"`
	Running      bool   `json:"running" doc:"only a running service is updated"`
	// RollbackImage is what the last update replaced, when it can be gone back to.
	RollbackImage string     `json:"rollback_image,omitempty"`
	RollbackAt    *time.Time `json:"rollback_at,omitempty"`
}

// CanUpdate reports whether the status offers an update of the image.
func (u UpdateInfo) CanUpdate() bool {
	return u.Running && (u.Status == stacks.UpdateDigest || u.Status == stacks.UpdatePulled)
}

// Updates is what a check found.
type Updates struct {
	Services   []UpdateInfo `json:"services"`
	StackState string       `json:"stack_state"`
}

// CheckUpdates asks the host's agent what the registries have for the images of
// the stack. It changes nothing.
func (f *Fleet) CheckUpdates(ctx context.Context, ref FileRef) (Updates, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return Updates{}, err
	}
	defer c.close()
	res, err := c.client.CheckUpdates(c.ctx, &agentpb.CheckUpdatesRequest{Project: ref.Project, Dir: ref.Dir})
	if err != nil {
		return Updates{}, fail(err)
	}
	out := Updates{StackState: res.GetStackState(), Services: []UpdateInfo{}}
	for _, u := range res.GetServices() {
		info := UpdateInfo{
			Service: u.GetService(), Image: u.GetImage(), Status: u.GetStatus(), Why: u.GetWhy(),
			RemoteDigest: u.GetRemoteDigest(), LocalDigest: u.GetLocalDigest(), NewTag: u.GetNewTag(), MajorJump: u.GetMajorJump(),
			TagFile: u.GetTagFile(), Plan: u.GetPlan(), TagPlan: u.GetTagPlan(), Running: u.GetRunning(), RollbackImage: u.GetRollbackImage(),
		}
		if u.GetRollbackAt() > 0 {
			t := time.Unix(u.GetRollbackAt(), 0).UTC()
			info.RollbackAt = &t
		}
		out.Services = append(out.Services, info)
	}
	f.noteUpdates(ref, out)
	return out, nil
}

// Update pulls the service's image and recreates it, or with UseTag takes the
// newer tag, going back if the new image is not healthy. The plan is what was
// reviewed; if the image or the registry has changed since, nothing runs. A
// stack that differs from its files, or uses variables that are not set, needs
// the confirmation.
func (f *Fleet) Update(ctx context.Context, req JobRequest) (store.Job, error) {
	if req.Service == "" || req.Plan == "" {
		return store.Job{}, fmt.Errorf("%w: an update names the service and the plan that was reviewed", ErrInvalid)
	}
	ref := FileRef{HostID: req.HostID, Project: req.Project, Dir: req.Dir}
	c, err := f.open(ctx, ref)
	if err != nil {
		return store.Job{}, err
	}
	pv, err := preview(c, ref, "")
	c.close()
	switch {
	case err != nil:
		return store.Job{}, err
	case pv.Error != "":
		return store.Job{}, fmt.Errorf("%w: compose cannot read the stack's files: %s", ErrInvalid, pv.Error)
	case pv.NeedsConfirmation && !req.Confirmed:
		return store.Job{}, fmt.Errorf("%w: the stack differs from its files, or uses variables that are not set", ErrConfirm)
	}
	req.Action = stacks.ActionUpdate
	return f.StartJob(ctx, req)
}

// Rollback goes back to the image the service's last update replaced.
func (f *Fleet) Rollback(ctx context.Context, req JobRequest) (store.Job, error) {
	if req.Service == "" {
		return store.Job{}, fmt.Errorf("%w: a rollback names the service", ErrInvalid)
	}
	req.Action = stacks.ActionRollback
	return f.StartJob(ctx, req)
}
