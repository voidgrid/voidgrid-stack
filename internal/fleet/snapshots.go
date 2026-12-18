package fleet

import (
	"context"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
)

// SnapshotInfo is the logs of one container, kept from before it was removed or
// recreated.
type SnapshotInfo struct {
	ID        string    `json:"id" doc:"send it back to read the logs"`
	Service   string    `json:"service"`
	Container string    `json:"container"`
	Reason    string    `json:"reason" doc:"what removed or recreated the container: down, redeploy, up, apply, update, update-failed or rollback"`
	At        time.Time `json:"at"`
	Size      int64     `json:"size"`
}

func snapshotInfo(s *agentpb.SnapshotInfo) SnapshotInfo {
	return SnapshotInfo{
		ID: s.GetId(), Service: s.GetService(), Container: s.GetContainer(), Reason: s.GetReason(),
		At: time.Unix(s.GetAtUnix(), 0).UTC(), Size: s.GetSize(),
	}
}

// Snapshots lists the logs kept for the stack, newest first.
func (f *Fleet) Snapshots(ctx context.Context, ref FileRef) ([]SnapshotInfo, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer c.close()
	res, err := c.client.ListSnapshots(c.ctx, &agentpb.SnapshotsRequest{Project: ref.Project, Dir: ref.Dir})
	if err != nil {
		return nil, fail(err)
	}
	out := []SnapshotInfo{}
	for _, s := range res.GetSnapshots() {
		out = append(out, snapshotInfo(s))
	}
	return out, nil
}

// Snapshot reads kept logs, with only the lines that contain filter, ignoring
// case, and the last tail of them if tail is not zero.
func (f *Fleet) Snapshot(ctx context.Context, ref FileRef, id, filter string, tail int) (SnapshotInfo, string, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return SnapshotInfo{}, "", err
	}
	defer c.close()
	res, err := c.client.ReadSnapshot(c.ctx, &agentpb.ReadSnapshotRequest{
		Project: ref.Project, Dir: ref.Dir, Id: id, Filter: filter, Tail: int32(max(0, min(tail, 1<<30))), //nolint:gosec // clamped
	})
	if err != nil {
		return SnapshotInfo{}, "", fail(err)
	}
	return snapshotInfo(res.GetSnapshot()), string(res.GetContent()), nil
}
