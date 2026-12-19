package fleet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// fileTimeout is longer than a call's usual: compose is asked about the files
// before and after a change.
const fileTimeout = time.Minute

// FileRef names a file of a stack as it was listed.
type FileRef struct {
	HostID  string
	Project string
	Dir     string
	File    string // as listed; empty for no file
}

// FileInfo is a file a stack's configuration comes from.
type FileInfo struct {
	Name     string `json:"name"`
	Kind     string `json:"kind" doc:"compose or env"`
	Editable bool   `json:"editable" doc:"false for a file outside the stack's directory"`
	Size     int64  `json:"size"`
}

func fileInfo(f *agentpb.StackFile) FileInfo {
	return FileInfo{Name: f.GetName(), Kind: f.GetKind(), Editable: f.GetEditable(), Size: f.GetSize()}
}

// Content is a file and what it holds.
type Content struct {
	FileInfo
	Content string `json:"content"`
	Hash    string `json:"hash" doc:"of the content; send it back when saving"`
}

// ServiceChange is what an apply does to a service.
type ServiceChange struct {
	Name    string `json:"name"`
	Change  string `json:"change" doc:"unchanged, recreate or create"`
	Drifted bool   `json:"drifted,omitempty" doc:"a container was made from configuration other than what the files say now"`
	// Because names the services whose recreation takes this one along.
	Because []string `json:"because,omitempty" doc:"services whose network, pid or ipc this one shares, and whose recreation takes it along"`
	Linked  bool     `json:"linked,omitempty" doc:"the service shares the namespace of another, so its hash cannot be compared with its container's"`
	Foreign string   `json:"foreign_compose_version,omitempty" doc:"the container was made by another version of Compose, so only an edit that changes the service recreates it"`
}

// Preview is what a change to a file would do, nothing yet written.
type Preview struct {
	Diff         string          `json:"diff"`
	Error        string          `json:"error,omitempty" doc:"why compose cannot read the files with this change"`
	CurrentError string          `json:"current_error,omitempty"`
	Services     []ServiceChange `json:"services"`
	Unset        []string        `json:"unset,omitempty" doc:"variables the files use that nothing sets"`
	Plan         string          `json:"plan" doc:"names this set of changes; an apply must carry it"`
	// NeedsConfirmation is set when something is recreated for a reason other
	// than the edit, or a variable is not set.
	NeedsConfirmation bool   `json:"needs_confirmation"`
	Hash              string `json:"hash,omitempty" doc:"of the file as it is now"`
	StackState        string `json:"stack_state"`
}

// Changed lists the services an apply would touch.
func (p Preview) Changed() []string {
	var out []string
	for _, s := range p.Services {
		if s.Change != string(stacks.ChangeNone) {
			out = append(out, s.Name)
		}
	}
	return out
}

// call is a connection to a host's agent for one request.
type call struct {
	client   agentpb.AgentClient
	host     store.Host
	profiles []string
	ctx      context.Context
	close    func()
}

func (f *Fleet) open(ctx context.Context, ref FileRef) (*call, error) {
	h, err := f.db.Host(ctx, ref.HostID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNoHost
	}
	if err != nil {
		return nil, err
	}
	profiles, err := f.db.StackProfiles(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	var presented []byte
	conn, err := f.dial(h, &presented)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	return &call{
		client: agentpb.NewAgentClient(conn), host: h, profiles: profiles[[2]string{ref.Dir, ref.Project}], ctx: ctx,
		close: func() {
			cancel()
			if err := conn.Close(); err != nil {
				slog.Debug("close the connection to a host", "err", err)
			}
		},
	}, nil
}

// fail turns what an agent answered into the errors callers know.
func fail(err error) error {
	msg := status.Convert(err).Message()
	switch status.Code(err) {
	case codes.NotFound:
		return ErrNoStack
	case codes.InvalidArgument, codes.PermissionDenied:
		return fmt.Errorf("%w: %s", ErrInvalid, msg)
	case codes.FailedPrecondition:
		return fmt.Errorf("%w: %s", ErrChanged, msg)
	case codes.Aborted:
		return ErrBusy
	case codes.Unimplemented:
		return fmt.Errorf("%w: this agent is too old for that: update it", ErrAgent)
	}
	return fmt.Errorf("%w: %s", ErrAgent, msg)
}

// Files lists a stack's files.
func (f *Fleet) Files(ctx context.Context, ref FileRef) ([]FileInfo, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer c.close()
	res, err := c.client.ListFiles(c.ctx, &agentpb.ListFilesRequest{Project: ref.Project, Dir: ref.Dir})
	if err != nil {
		return nil, fail(err)
	}
	out := []FileInfo{}
	for _, file := range res.GetFiles() {
		out = append(out, fileInfo(file))
	}
	return out, nil
}

// File reads one of them.
func (f *Fleet) File(ctx context.Context, ref FileRef) (Content, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return Content{}, err
	}
	defer c.close()
	res, err := c.client.ReadFile(c.ctx, &agentpb.FileRequest{Project: ref.Project, Dir: ref.Dir, File: ref.File})
	if err != nil {
		return Content{}, fail(err)
	}
	return Content{FileInfo: fileInfo(res.GetFile()), Content: string(res.GetContent()), Hash: res.GetHash()}, nil
}

// BackupInfo is a copy the agent kept of a file before a save.
type BackupInfo struct {
	ID   string    `json:"id" doc:"names the copy; give it to read it"`
	Time time.Time `json:"time"`
	Size int64     `json:"size"`
}

// BackupContent is a kept copy and what it holds.
type BackupContent struct {
	BackupInfo
	Content string `json:"content"`
}

// Backups lists the copies kept of a file, newest first.
func (f *Fleet) Backups(ctx context.Context, ref FileRef) ([]BackupInfo, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer c.close()
	res, err := c.client.ListBackups(c.ctx, &agentpb.FileRequest{Project: ref.Project, Dir: ref.Dir, File: ref.File})
	if err != nil {
		return nil, fail(err)
	}
	out := []BackupInfo{}
	for _, b := range res.GetBackups() {
		out = append(out, BackupInfo{ID: b.GetId(), Time: time.Unix(b.GetTime(), 0).UTC(), Size: b.GetSize()})
	}
	return out, nil
}

// Backup reads one kept copy. Restoring it is saving its content, which goes
// through the same review and the same copy of what it replaces.
func (f *Fleet) Backup(ctx context.Context, ref FileRef, id string) (BackupContent, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return BackupContent{}, err
	}
	defer c.close()
	res, err := c.client.ReadBackup(c.ctx, &agentpb.ReadBackupRequest{Project: ref.Project, Dir: ref.Dir, File: ref.File, Id: id})
	if err != nil {
		return BackupContent{}, fail(err)
	}
	b := res.GetBackup()
	return BackupContent{BackupInfo: BackupInfo{ID: b.GetId(), Time: time.Unix(b.GetTime(), 0).UTC(), Size: b.GetSize()}, Content: string(res.GetContent())}, nil
}

// PreviewFile says what saving content in the file would change, and what an
// apply would then do. With no file in ref it says what an apply does now.
func (f *Fleet) PreviewFile(ctx context.Context, ref FileRef, content string) (Preview, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return Preview{}, err
	}
	defer c.close()
	return preview(c, ref, content)
}

func preview(c *call, ref FileRef, content string) (Preview, error) {
	res, err := c.client.PreviewFile(c.ctx, &agentpb.WriteFileRequest{
		Project: ref.Project, Dir: ref.Dir, File: ref.File, Content: []byte(content), Profiles: c.profiles,
	})
	if err != nil {
		return Preview{}, fail(err)
	}
	out := Preview{
		Diff: res.GetDiff(), Error: res.GetError(), CurrentError: res.GetCurrentError(), Unset: res.GetUnset(),
		Plan: res.GetPlan(), NeedsConfirmation: res.GetNeedsConfirmation(), Hash: res.GetHash(), StackState: res.GetStackState(),
		Services: []ServiceChange{},
	}
	for _, s := range res.GetServices() {
		out.Services = append(out.Services, ServiceChange{Name: s.GetName(), Change: s.GetChange(), Drifted: s.GetDrifted(), Because: s.GetBecause(), Foreign: s.GetForeignVersion(), Linked: s.GetLinked()})
	}
	return out, nil
}

// SaveFile writes the content, if the file is as it was when baseHash was taken.
// The agent keeps a copy of what it replaces. It returns the new hash.
func (f *Fleet) SaveFile(ctx context.Context, ref FileRef, content, baseHash string) (string, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return "", err
	}
	defer c.close()
	return f.save(c, ref, content, baseHash)
}

func (f *Fleet) save(c *call, ref FileRef, content, baseHash string) (string, error) {
	res, err := c.client.WriteFile(c.ctx, &agentpb.WriteFileRequest{
		Project: ref.Project, Dir: ref.Dir, File: ref.File, Content: []byte(content), BaseHash: baseHash, Profiles: c.profiles,
	})
	if err != nil {
		return "", fail(err)
	}
	f.list(f.base, c.host) // the stack now parses differently
	return res.GetHash(), nil
}

// Apply brings the services that differ from the files to what the files say,
// and only those. The plan is what the caller reviewed; if the stack has
// changed since, nothing runs. Warnings in the plan must be confirmed.
func (f *Fleet) Apply(ctx context.Context, req JobRequest) (store.Job, error) {
	ref := FileRef{HostID: req.HostID, Project: req.Project, Dir: req.Dir}
	c, err := f.open(ctx, ref)
	if err != nil {
		return store.Job{}, err
	}
	pv, err := preview(c, ref, "")
	c.close()
	if err != nil {
		return store.Job{}, err
	}
	return f.apply(ctx, req, pv)
}

func (f *Fleet) apply(ctx context.Context, req JobRequest, pv Preview) (store.Job, error) {
	switch {
	case pv.Error != "":
		return store.Job{}, fmt.Errorf("%w: compose cannot read the stack's files: %s", ErrInvalid, pv.Error)
	case req.Plan == "" || pv.Plan != req.Plan:
		return store.Job{}, fmt.Errorf("%w: the stack is not as the plan was made: review it again", ErrChanged)
	case len(pv.Changed()) == 0:
		return store.Job{}, fmt.Errorf("%w: nothing differs from what runs", ErrInvalid)
	case pv.NeedsConfirmation && !req.Confirmed:
		return store.Job{}, fmt.Errorf("%w: the plan recreates services the edit did not change, or uses variables that are not set", ErrConfirm)
	}
	req.Action = stacks.ActionApply
	return f.StartJob(ctx, req)
}

// SaveAndApply saves the content, then applies, as one reviewed step: the plan
// is checked against the file as it would be before anything is written. If the
// apply cannot start, the file is saved all the same, which the error says.
func (f *Fleet) SaveAndApply(ctx context.Context, ref FileRef, content, baseHash string, req JobRequest) (store.Job, error) {
	c, err := f.open(ctx, ref)
	if err != nil {
		return store.Job{}, err
	}
	pv, err := preview(c, ref, content)
	if err == nil {
		err = checkReviewed(pv, req)
	}
	if err != nil {
		c.close()
		return store.Job{}, err
	}
	_, err = f.save(c, ref, content, baseHash)
	c.close()
	if err != nil {
		return store.Job{}, err
	}
	job, err := f.apply(ctx, req, pv)
	if err != nil {
		return store.Job{}, fmt.Errorf("the file was saved, but the apply did not start: %w", err)
	}
	return job, nil
}

// checkReviewed refuses a change whose plan is not the one reviewed, or whose
// warnings are not confirmed, before anything is written.
func checkReviewed(pv Preview, req JobRequest) error {
	switch {
	case pv.Error != "":
		return fmt.Errorf("%w: compose cannot read the files with this change: %s", ErrInvalid, pv.Error)
	case req.Plan == "" || pv.Plan != req.Plan:
		return fmt.Errorf("%w: the stack is not as the plan was made: review it again", ErrChanged)
	case pv.NeedsConfirmation && !req.Confirmed:
		return fmt.Errorf("%w: the plan recreates services the edit did not change, or uses variables that are not set", ErrConfirm)
	}
	return nil
}
