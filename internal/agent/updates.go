package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/images"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/snapshots"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

// Registry is what the agent asks of image registries.
type Registry interface {
	Digest(ctx context.Context, r images.Ref) (string, error)
	Tags(ctx context.Context, r images.Ref) ([]string, error)
}

const (
	// checkTimeout bounds what one service's check asks of a registry.
	checkTimeout = 20 * time.Second
	// startTimeout is what an update, started by a call that must answer in
	// seconds, may spend checking that what was reviewed is still so.
	startTimeout = 8 * time.Second
	checkWorkers = 4

	defaultHealthWait   = 2 * time.Minute
	defaultHealthPoll   = 2 * time.Second
	defaultHealthSettle = 10 * time.Second
)

// record is what an update replaced, kept so it can be gone back to.
type record struct {
	Image   string    `json:"image"`    // as the files had it
	ImageID string    `json:"image_id"` // what the container ran
	At      time.Time `json:"at"`
	// File is set when the update edited a compose file: its name, the copy
	// of what it was, and the hash of what the update wrote.
	File       string `json:"file,omitempty"`
	FileBackup string `json:"file_backup,omitempty"`
	FileHash   string `json:"file_hash,omitempty"`
}

func (s *service) recordsPath(st stacks.Stack) string {
	return filepath.Join(s.agent.dir, "updates", s.stackKey(st)+".json")
}

// stackKey names the stack for files the agent keeps.
func (s *service) stackKey(st stacks.Stack) string {
	return safeName(st.Project) + "-" + hashOf([]byte(st.Dir + "\x00" + st.Project))[:8]
}

func (s *service) loadRecords(st stacks.Stack) map[string]record {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	return s.readRecords(st)
}

func (s *service) readRecords(st stacks.Stack) map[string]record {
	out := map[string]record{}
	if b, err := os.ReadFile(s.recordsPath(st)); err == nil {
		if err := json.Unmarshal(b, &out); err != nil {
			slog.Warn("read the update records", "stack", st.Project, "err", err)
			return map[string]record{}
		}
	}
	return out
}

// setRecord keeps what an update replaced, or with a nil record forgets it.
func (s *service) setRecord(st stacks.Stack, svc string, r *record) error {
	s.recMu.Lock()
	defer s.recMu.Unlock()
	all := s.readRecords(st)
	if r == nil {
		delete(all, svc)
	} else {
		all[svc] = *r
	}
	b, err := json.Marshal(all)
	if err != nil {
		return err
	}
	path := s.recordsPath(st)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *service) engine() *docker.Client { return docker.New(s.host.DockerSocket) }

func running(svc stacks.Service) []stacks.Container {
	var out []stacks.Container
	for _, c := range svc.Containers {
		if c.State == "running" && !c.Idle {
			out = append(out, c)
		}
	}
	return out
}

// CheckUpdates implements the Agent service.
func (s *service) CheckUpdates(ctx context.Context, req *agentpb.CheckUpdatesRequest) (*agentpb.CheckUpdatesResponse, error) {
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	out := &agentpb.CheckUpdatesResponse{StackState: st.State(), Services: make([]*agentpb.UpdateInfo, len(st.Service))}
	records := s.loadRecords(st)
	var wg sync.WaitGroup
	sem := make(chan struct{}, checkWorkers)
	for i, svc := range st.Service {
		if svc.Orphan {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, checkTimeout)
			defer cancel()
			out.Services[i] = s.checkService(cctx, st, svc, records)
		})
	}
	wg.Wait()
	out.Services = slices.DeleteFunc(out.Services, func(u *agentpb.UpdateInfo) bool { return u == nil })
	return out, nil
}

// digestOf is the digest an image of this repository is known by on this host.
func digestOf(repoDigests []string, ref images.Ref) (string, []string) {
	var all []string
	for _, d := range repoDigests {
		if name, digest, ok := strings.Cut(d, "@"); ok && strings.HasSuffix(name, strings.TrimPrefix(ref.Repo, "library/")) {
			all = append(all, digest)
		}
	}
	if len(all) == 0 {
		return "", nil
	}
	return all[0], all
}

// checkService says what the registry has for the service's image. It never
// changes anything.
func (s *service) checkService(ctx context.Context, st stacks.Stack, svc stacks.Service, records map[string]record) *agentpb.UpdateInfo {
	u := &agentpb.UpdateInfo{Service: svc.Name, Image: svc.Image, Running: len(running(svc)) > 0}
	if r, ok := records[svc.Name]; ok {
		if _, err := s.engine().Image(ctx, r.ImageID); err == nil {
			u.RollbackImage, u.RollbackAt = r.Image, r.At.Unix()
		}
	}
	skip := func(status, why string) *agentpb.UpdateInfo {
		u.Status, u.Why = status, why
		return u
	}
	if svc.Image == "" {
		return skip(stacks.UpdateSkipped, "the service has no image: it is built")
	}
	ref, err := images.Parse(svc.Image)
	if err != nil {
		return skip(stacks.UpdateSkipped, err.Error())
	}
	if ref.Digest != "" {
		return skip(stacks.UpdateSkipped, "the image is pinned by digest")
	}
	remote, err := s.registry.Digest(ctx, ref)
	if err != nil {
		why := err.Error()
		if errors.Is(err, images.ErrNotFound) {
			why += " (is it built or loaded on this host only?)"
		}
		return skip(stacks.UpdateUnknown, why)
	}
	u.RemoteDigest = remote
	local, err := s.engine().Image(ctx, svc.Image)
	switch {
	case errors.Is(err, docker.ErrNoImage):
		u.Status = stacks.UpdateDigest // not pulled here yet
	case err != nil:
		return skip(stacks.UpdateUnknown, err.Error())
	default:
		first, known := digestOf(local.RepoDigests, ref)
		u.LocalDigest = first
		switch {
		case len(known) == 0:
			return skip(stacks.UpdateUnknown, "the image on this host has no registry digest: it was built or loaded here")
		case slices.Contains(known, remote):
			u.LocalDigest = remote
			u.Status = stacks.UpdateCurrent
			for _, c := range running(svc) {
				if c.ImageID != local.ID {
					u.Status = stacks.UpdatePulled
				}
			}
		default:
			u.Status = stacks.UpdateDigest
		}
	}
	u.Plan = stacks.UpdateID(svc.Name, svc.Image, u.Status, remote, u.LocalDigest, "", false)
	if tags, err := s.registry.Tags(ctx, ref); err == nil {
		var major bool
		if u.NewTag, major = images.NewerTag(ref.Tag, tags); u.NewTag != "" {
			u.MajorJump = major
			s.tagFile(st, svc.Image, u)
		}
	}
	return u
}

// tagFile finds the one compose file with the service's image line, if there is
// one: the tag is edited only where it can be done with certainty.
func (s *service) tagFile(st stacks.Stack, image string, u *agentpb.UpdateInfo) {
	var found []string
	for _, f := range stacks.FilesOf(st) {
		if f.Kind != stacks.KindCompose || !f.Editable {
			continue
		}
		b, err := readFile(f)
		if err != nil {
			continue
		}
		for range lineCount(string(b), image) {
			found = append(found, f.Name)
		}
	}
	if len(found) != 1 {
		u.Why = fmt.Sprintf("the image %q is not written once in the stack's compose files (a variable, or shared by services): edit the tag by hand", image)
		return
	}
	u.TagFile = found[0]
	u.TagPlan = stacks.UpdateID(u.Service, image, u.Status, u.RemoteDigest, u.LocalDigest, u.NewTag, true)
}

func lineCount(content, image string) []struct{} {
	_, n := stacks.EditImage(content, image, image)
	return make([]struct{}, n)
}

// unit is an update or a rollback, worked out and checked before it starts.
type unit struct {
	st       stacks.Stack
	profiles []string
	service  string
	targets  []string // the service, and those that share its namespace
	info     *agentpb.UpdateInfo
	useTag   bool
}

// updateJob checks that what was reviewed is what is there, and returns the work.
func (s *service) updateJob(ctx context.Context, st stacks.Stack, req *agentpb.StartJobRequest, rollback bool) (func(context.Context, io.Writer) (int, error), error) {
	name := req.GetService()
	var svc stacks.Service
	i := slices.IndexFunc(st.Service, func(x stacks.Service) bool { return x.Name == name && !x.Orphan })
	if name == "" || i < 0 {
		return nil, status.Error(codes.InvalidArgument, "an update or a rollback is for one service of the stack")
	}
	svc = st.Service[i]
	u := &unit{st: st, profiles: req.GetProfiles(), service: name, useTag: req.GetUseTag()}
	q := st.Query()
	q.Files = stacks.ComposeFiles(st)
	shape, err := s.compose.Shape(ctx, q, nil)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "compose cannot read the stack's files: %s", shorten(err.Error()))
	}
	u.targets = append([]string{name}, stacks.Dependents(shape, name)...)
	if len(svc.Containers) == 0 || !rollback && len(running(svc)) == 0 {
		return nil, status.Error(codes.InvalidArgument, "the service is not running: only running services are updated (an idle one is waiting on Sablier)")
	}
	if rollback {
		if slices.ContainsFunc(svc.Containers, func(c stacks.Container) bool { return c.Idle }) {
			return nil, status.Error(codes.InvalidArgument, "the service is idle, waiting on Sablier: a rollback would start it")
		}
		rec, ok := s.loadRecords(st)[name]
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "there is no update of this service to go back from")
		}
		return func(ctx context.Context, out io.Writer) (int, error) { return s.runRollback(ctx, u, rec, out) }, nil
	}
	cctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	records := map[string]record{}
	u.info = s.checkService(cctx, st, svc, records)
	want := u.info.GetPlan()
	if u.useTag {
		want = u.info.GetTagPlan()
	}
	switch {
	case req.GetPlan() == "":
		return nil, status.Error(codes.InvalidArgument, "an update needs the plan that was reviewed")
	case want == "" || req.GetPlan() != want:
		return nil, status.Error(codes.FailedPrecondition, "the image, or what the registry has for it, has changed since the plan was made: review it again")
	case !u.useTag && u.info.GetStatus() != stacks.UpdateDigest && u.info.GetStatus() != stacks.UpdatePulled:
		return nil, status.Error(codes.InvalidArgument, "there is nothing to update: the image is current")
	}
	p := s.compute(ctx, st, req.GetProfiles(), nil)
	if p.nextErr != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "compose cannot read the stack's files: %s", shorten(p.nextErr.Error()))
	}
	if p.plan.NeedsConfirmation() && !req.GetConfirmed() {
		return nil, status.Error(codes.InvalidArgument, "the stack differs from its files, or uses variables that are not set. Confirm to go on")
	}
	return func(ctx context.Context, out io.Writer) (int, error) { return s.runUpdate(ctx, u, out) }, nil
}

func (s *service) say(out io.Writer, format string, a ...any) {
	_, _ = fmt.Fprintf(out, format+"\n", a...)
}

// compose runs compose for the unit's stack.
func (s *service) compose1(ctx context.Context, u *unit, out io.Writer, args ...string) (int, error) {
	return s.compose.Run(ctx, u.st.Query(), u.profiles, args, out)
}

// recreate recreates the unit's services, and those that share their namespace.
func (s *service) recreate(ctx context.Context, u *unit, out io.Writer, force bool) (int, error) {
	args, err := stacks.ApplyArgs(u.targets)
	if err != nil {
		return 1, err
	}
	if force {
		args = slices.Insert(args, 3, "--force-recreate")
	}
	return s.compose1(ctx, u, out, args...)
}

// fileEdit is a compose file changed by an update.
type fileEdit struct {
	file   stacks.File
	old    []byte
	backup string
	hash   string
}

// editTag changes the service's image line in file to newImage, keeping a copy.
func (s *service) editTag(u *unit, newImage string) (*fileEdit, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	f, err := file(u.st, u.info.GetTagFile())
	if err != nil {
		return nil, err
	}
	old, err := readFile(f)
	if err != nil {
		return nil, err
	}
	content, n := stacks.EditImage(string(old), u.info.GetImage(), newImage)
	if n != 1 {
		return nil, fmt.Errorf("the image line is not in %s as it was: %d matches", f.Name, n)
	}
	backup, err := s.backup(u.st, f, old)
	if err != nil {
		return nil, fmt.Errorf("keep a copy of %s: %w", f.Name, err)
	}
	if err := replaceFile(f.Real, []byte(content)); err != nil {
		return nil, err
	}
	return &fileEdit{file: f, old: old, backup: backup, hash: hashOf([]byte(content))}, nil
}

func (s *service) restoreFile(e *fileEdit) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return replaceFile(e.file.Real, e.old)
}

// runUpdate pulls and recreates the service, and goes back if it does not come
// up healthy.
func (s *service) runUpdate(ctx context.Context, u *unit, out io.Writer) (int, error) {
	image := u.info.GetImage()
	prev := record{Image: image, At: time.Now().UTC()}
	for _, svc := range u.st.Service {
		if svc.Name == u.service {
			if rs := running(svc); len(rs) > 0 {
				prev.ImageID = rs[0].ImageID
			}
		}
	}
	var edit *fileEdit
	if u.useTag {
		newImage, err := images.WithTag(image, u.info.GetNewTag())
		if err != nil {
			return 1, err
		}
		s.say(out, "editing %s: image %s -> %s", u.info.GetTagFile(), image, newImage)
		if edit, err = s.editTag(u, newImage); err != nil {
			s.say(out, "could not edit the file: %v", err)
			return 1, nil
		}
		prev.File, prev.FileBackup, prev.FileHash = edit.file.Name, edit.backup, edit.hash
		if p := s.compute(ctx, u.st, u.profiles, nil); p.nextErr != nil {
			s.say(out, "compose cannot read the files with the new tag: %s", shorten(p.nextErr.Error()))
			s.undoEdit(out, edit)
			return 1, nil
		}
	}
	s.say(out, "pulling %s", u.service)
	if code, err := s.compose1(ctx, u, out, "pull", u.service); err != nil || code != 0 {
		s.say(out, "the pull failed: nothing was recreated")
		if edit != nil {
			s.undoEdit(out, edit)
		}
		return code, err
	}
	s.keepLogs(ctx, u.st, u.targets, false, snapshots.ReasonUpdate, out)
	s.say(out, "recreating %s", strings.Join(u.targets, ", "))
	code, err := s.recreate(ctx, u, out, false)
	ok := err == nil && code == 0
	if ok {
		var why string
		if ok, why = s.waitHealthy(ctx, u, out); !ok {
			s.say(out, "the new image is not healthy: %s", why)
		}
	}
	if !ok {
		// What the new image printed is the best clue to why it failed, and
		// going back removes it.
		s.keepLogs(ctx, u.st, u.targets, false, snapshots.ReasonUpdateFailed, out)
		s.revert(ctx, u, prev, edit, out)
		return 1, nil
	}
	if err := s.setRecord(u.st, u.service, &prev); err != nil {
		s.say(out, "updated, but the previous image could not be recorded for a rollback: %v", err)
	}
	s.say(out, "updated %s and it is healthy", u.service)
	return 0, nil
}

func (s *service) undoEdit(out io.Writer, e *fileEdit) {
	if err := s.restoreFile(e); err != nil {
		s.say(out, "could not put %s back: %v. The copy is at %s", e.file.Name, err, e.backup)
		return
	}
	s.say(out, "put %s back as it was", e.file.Name)
}

// repoOf is the image as written, without its tag.
func repoOf(image string) string {
	i, j := strings.LastIndex(image, "/"), strings.LastIndex(image, ":")
	if j > i {
		return image[:j]
	}
	return image
}

// goBack makes the service run what it ran before: the file as it was, or the
// tag on the image it ran, and then a recreate.
func (s *service) goBack(ctx context.Context, u *unit, prev record, edit *fileEdit, out io.Writer) error {
	if edit != nil {
		if err := s.restoreFile(edit); err != nil {
			return fmt.Errorf("put %s back: %w", edit.file.Name, err)
		}
		s.say(out, "put %s back as it was", edit.file.Name)
	} else {
		ref, err := images.Parse(prev.Image)
		if err != nil {
			return err
		}
		if _, err := s.engine().Image(ctx, prev.ImageID); err != nil {
			return fmt.Errorf("the image it ran (%.19s) is no longer on this host: %w", prev.ImageID, err)
		}
		if err := s.engine().TagImage(ctx, prev.ImageID, repoOf(prev.Image), ref.Tag); err != nil {
			return fmt.Errorf("tag the previous image: %w", err)
		}
		s.say(out, "tagged %s as the image it ran", prev.Image)
	}
	if code, err := s.recreate(ctx, u, out, true); err != nil || code != 0 {
		return fmt.Errorf("recreate it: exit %d, %v", code, err)
	}
	return nil
}

// revert goes back after a failed update, and says how that went.
func (s *service) revert(ctx context.Context, u *unit, prev record, edit *fileEdit, out io.Writer) {
	s.say(out, "going back to %s", prev.Image)
	if err := s.goBack(ctx, u, prev, edit, out); err != nil {
		s.say(out, "COULD NOT GO BACK: %v", err)
		return
	}
	if ok, why := s.waitHealthy(ctx, u, out); !ok {
		s.say(out, "it went back, but is not healthy either: %s", why)
		return
	}
	s.say(out, "rolled back: %s runs what it ran before, and is healthy. The update failed", u.service)
}

// runRollback goes back to what the last update of the service replaced.
func (s *service) runRollback(ctx context.Context, u *unit, rec record, out io.Writer) (int, error) {
	var edit *fileEdit
	if rec.File != "" {
		f, err := file(u.st, rec.File)
		if err != nil {
			s.say(out, "cannot roll back: %v", err)
			return 1, nil
		}
		now, err := readFile(f)
		if err != nil || hashOf(now) != rec.FileHash {
			s.say(out, "cannot roll back: %s has been changed since the update, so putting its old copy back would lose that. Edit the tag by hand", rec.File)
			return 1, nil
		}
		old, err := readBackup(s.agent.dir, rec.FileBackup)
		if err != nil {
			s.say(out, "cannot roll back: the copy of %s from before the update is gone: %v", rec.File, err)
			return 1, nil
		}
		edit = &fileEdit{file: f, old: old, backup: rec.FileBackup}
	}
	s.keepLogs(ctx, u.st, u.targets, false, snapshots.ReasonRollback, out)
	s.say(out, "rolling %s back to %s", u.service, rec.Image)
	if err := s.goBack(ctx, u, rec, edit, out); err != nil {
		s.say(out, "could not roll back: %v", err)
		return 1, nil
	}
	if ok, why := s.waitHealthy(ctx, u, out); !ok {
		s.say(out, "it went back, but is not healthy: %s", why)
		return 1, nil
	}
	if err := s.setRecord(u.st, u.service, nil); err != nil {
		s.say(out, "rolled back, but the record of the update could not be removed: %v", err)
	}
	s.say(out, "rolled back: %s runs %s and is healthy", u.service, rec.Image)
	return 0, nil
}

// readBackup reads a copy the agent made, and only that: the path comes from
// the agent's own record, and must still be inside its backups.
func readBackup(dir, path string) ([]byte, error) {
	root := filepath.Join(dir, "backups") + string(filepath.Separator)
	if !strings.HasPrefix(filepath.Clean(path), root) {
		return nil, errors.New("not one of the agent's copies")
	}
	return os.ReadFile(path) //nolint:gosec // checked above to be one of the agent's own copies
}

// judge looks at the containers of the services: failed, still waiting, or all
// running, and whether each says so itself with a healthcheck.
func judge(containers []docker.Container, services []string) (verdict, why string, checked bool) {
	checked = true
	for _, name := range services {
		found := false
		for _, c := range containers {
			if c.Labels["com.docker.compose.service"] != name || c.Labels["com.docker.compose.oneoff"] == "True" {
				continue
			}
			found = true
			c0 := strings.TrimPrefix(firstName(c), "/")
			switch {
			case c.State == "exited" || c.State == "dead":
				return "fail", c0 + " " + c.State, false
			case c.State != "running":
				return "wait", "", false
			case strings.HasSuffix(c.Status, "(unhealthy)"):
				return "fail", c0 + " is unhealthy", false
			case strings.HasSuffix(c.Status, "(health: starting)"):
				return "wait", "", false
			case !strings.HasSuffix(c.Status, "(healthy)"):
				checked = false
			}
		}
		if !found {
			return "wait", "", false
		}
	}
	return "ok", "", checked
}

func firstName(c docker.Container) string {
	if len(c.Names) > 0 {
		return c.Names[0]
	}
	return c.ID
}

// waitHealthy waits for the unit's services to run: healthy where they have a
// healthcheck, and still running after a few seconds where they have none. It
// returns at once when one has failed.
func (s *service) waitHealthy(ctx context.Context, u *unit, out io.Writer) (ok bool, why string) {
	wait, poll, settle := s.host.HealthWait, s.host.HealthPoll, s.host.HealthSettle
	if wait <= 0 {
		wait = defaultHealthWait
	}
	if poll <= 0 {
		poll = defaultHealthPoll
	}
	if settle <= 0 {
		settle = defaultHealthSettle
	}
	deadline := time.Now().Add(wait)
	var steady time.Time
	for {
		cs, err := s.engine().ComposeContainers(ctx)
		if err != nil {
			return false, err.Error()
		}
		cs = slices.DeleteFunc(cs, func(c docker.Container) bool { return c.Labels["com.docker.compose.project"] != u.st.Project })
		verdict, why, checked := judge(cs, u.targets)
		switch {
		case verdict == "fail":
			return false, why
		case verdict == "ok" && checked:
			return true, ""
		case verdict == "ok":
			if steady.IsZero() {
				steady = time.Now()
				s.say(out, "running, with no healthcheck: watching it for %s", settle)
			}
			if time.Since(steady) >= settle {
				return true, ""
			}
		default:
			steady = time.Time{}
		}
		if time.Now().After(deadline) {
			return false, fmt.Sprintf("not running and healthy after %s", wait)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err().Error()
		case <-time.After(poll):
		}
	}
}
