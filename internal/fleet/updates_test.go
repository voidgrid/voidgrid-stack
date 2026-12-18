package fleet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/agent"
	"github.com/voidgrid/voidgrid-stack/internal/images"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

const (
	oldDigest = "sha256:" + "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	newDigest = "sha256:" + "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	oldImage  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newImage  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// fakeRegistry answers for one repository.
type fakeRegistry struct {
	mu     sync.Mutex
	digest string
	tags   []string
	err    error
}

func (f *fakeRegistry) Digest(context.Context, images.Ref) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.digest, f.err
}

func (f *fakeRegistry) Tags(context.Context, images.Ref) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tags, f.err
}

func (f *fakeRegistry) set(digest string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digest = digest
}

// updateRig is a stack running nginx:1.27 from image oldImage, which the
// registry has moved on from.
type updateRig struct {
	*rig
	dir      string
	ref      FileRef
	registry *fakeRegistry
	state    *struct {
		sync.Mutex
		status, imageID string
	}
}

const updateCompose = "services:\n  app:\n    image: nginx:1.27\n"

func newUpdateRig(t *testing.T) *updateRig {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "web")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(updateCompose), 0o600); err != nil {
		t.Fatal(err)
	}
	u := &updateRig{dir: dir, registry: &fakeRegistry{digest: newDigest, tags: []string{"1.27", "1.28", "2.0", "latest"}}}
	u.state = &struct {
		sync.Mutex
		status, imageID string
	}{status: "Up 1 hour (healthy)", imageID: oldImage}
	engine := &engineLog{images: map[string]string{
		"nginx:1.27": `{"Id":"` + oldImage + `","RepoDigests":["nginx@` + oldDigest + `"]}`,
		oldImage:     `{"Id":"` + oldImage + `","RepoDigests":["nginx@` + oldDigest + `"]}`,
	}}
	engine.containers = func() string {
		u.state.Lock()
		defer u.state.Unlock()
		return fmt.Sprintf(`[{"Id":"abc123def4567890","Names":["/web-app-1"],"Image":"nginx:1.27","ImageID":%q,"State":"running","Status":%q,"Labels":{
			"com.docker.compose.project":"web","com.docker.compose.service":"app","com.docker.compose.config-hash":"h-old",
			"com.docker.compose.version":"5.8.1","com.docker.compose.project.working_dir":%q}}]`, u.state.imageID, u.state.status, dir)
	}
	u.rig = newRigWith(t, dir, engine, func(h *agent.Host) {
		h.Registry = u.registry
		h.HealthWait, h.HealthPoll, h.HealthSettle = 300*time.Millisecond, 5*time.Millisecond, 20*time.Millisecond
	}, filepath.Dir(dir))
	u.compose.config = `{"name":"web","services":{"app":{"image":"nginx:1.27"}}}`
	u.fleet.ListAll(context.Background())
	u.ref = FileRef{HostID: u.host.ID, Project: "web", Dir: dir}
	return u
}

func (u *updateRig) check(t *testing.T) UpdateInfo {
	t.Helper()
	ups, err := u.fleet.CheckUpdates(context.Background(), u.ref)
	if err != nil || len(ups.Services) != 1 {
		t.Fatalf("check = %+v, %v", ups, err)
	}
	return ups.Services[0]
}

func (u *updateRig) update(info UpdateInfo, tag, confirmed bool) (store.Job, error) {
	plan := info.Plan
	if tag {
		plan = info.TagPlan
	}
	return u.fleet.Update(context.Background(), JobRequest{
		HostID: u.host.ID, Project: "web", Dir: u.dir, Service: "app", Actor: "tester", Plan: plan, UseTag: tag, Confirmed: confirmed,
	})
}

func (u *updateRig) output(id string) string {
	_, out, _, _ := u.fleet.Output(context.Background(), id, 0)
	return out
}

func TestACheckSaysWhatTheRegistryHas(t *testing.T) {
	u := newUpdateRig(t)
	got := u.check(t)
	if got.Status != "digest" || got.RemoteDigest != newDigest || got.LocalDigest != oldDigest || !got.CanUpdate() {
		t.Errorf("a moved tag = %+v", got)
	}
	if got.NewTag != "2.0" || !got.MajorJump || got.TagFile != "compose.yaml" || got.Plan == "" || got.TagPlan == "" || got.Plan == got.TagPlan {
		t.Errorf("a newer tag = %+v", got)
	}

	u.registry.set(oldDigest)
	if got := u.check(t); got.Status != "current" || got.CanUpdate() {
		t.Errorf("the same image = %+v", got)
	}

	// The host pulled the new image, but the container still runs the old.
	u.engine.mu.Lock()
	u.engine.images["nginx:1.27"] = `{"Id":"` + newImage + `","RepoDigests":["nginx@` + oldDigest + `"]}`
	u.engine.mu.Unlock()
	if got := u.check(t); got.Status != "pulled" || !got.CanUpdate() {
		t.Errorf("pulled but not running = %+v", got)
	}

	u.registry.mu.Lock()
	u.registry.err = images.ErrAuth
	u.registry.mu.Unlock()
	if got := u.check(t); got.Status != "unknown" || !strings.Contains(got.Why, "credentials") || got.CanUpdate() {
		t.Errorf("a registry that wants credentials = %+v", got)
	}
}

func TestAnUpdatePullsRecreatesAndKeepsTheOldImageForARollback(t *testing.T) {
	u := newUpdateRig(t)
	ctx := context.Background()
	info := u.check(t)
	job, err := u.update(info, false, false)
	if err != nil {
		t.Fatal(err)
	}
	done := u.ended(job.ID)
	if done.Status != store.JobSucceeded || done.Action != "update" || done.Service != "app" {
		t.Fatalf("job = %+v\n%s", done, u.output(job.ID))
	}
	var ran []string
	for _, r := range u.compose.runs {
		ran = append(ran, strings.Join(r, " "))
	}
	if want := []string{"pull app", "up -d --no-deps app"}; !slices.Equal(ran, want) {
		t.Errorf("compose ran %v, want %v", ran, want)
	}
	if out := u.output(job.ID); !strings.Contains(out, "updated app and it is healthy") {
		t.Errorf("output = %q", out)
	}
	if got := readText(filepath.Join(u.dir, "compose.yaml")); got != updateCompose {
		t.Errorf("a digest update changed the file: %q", got)
	}
	if after := u.check(t); after.RollbackImage != "nginx:1.27" || after.RollbackAt == nil {
		t.Errorf("no rollback offered: %+v", after)
	}

	// Going back: the old image is tagged again, and the service recreated.
	u.compose.mu.Lock()
	u.compose.runs = nil
	u.compose.mu.Unlock()
	back, err := u.fleet.Rollback(ctx, JobRequest{HostID: u.host.ID, Project: "web", Dir: u.dir, Service: "app", Actor: "tester"})
	if err != nil {
		t.Fatal(err)
	}
	if j := u.ended(back.ID); j.Status != store.JobSucceeded {
		t.Fatalf("rollback = %+v\n%s", j, u.output(back.ID))
	}
	if got := u.compose.runs; len(got) != 1 || strings.Join(got[0], " ") != "up -d --no-deps --force-recreate app" {
		t.Errorf("rollback ran %v", got)
	}
	if got := u.engine.all(); !slices.Contains(got, "POST /images/"+oldImage+"/tag") {
		t.Errorf("the old image was not tagged again: %v", got)
	}
	if again := u.check(t); again.RollbackImage != "" {
		t.Errorf("the rollback is still offered: %+v", again)
	}
	if _, err := u.fleet.Rollback(ctx, JobRequest{HostID: u.host.ID, Project: "web", Dir: u.dir, Service: "app"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a second rollback = %v", err)
	}
}

func TestAnUpdateThatDoesNotComeUpHealthyGoesBack(t *testing.T) {
	u := newUpdateRig(t)
	info := u.check(t)
	u.state.Lock()
	u.state.status = "Up 3 seconds (unhealthy)"
	u.state.Unlock()
	job, err := u.update(info, false, false)
	if err != nil {
		t.Fatal(err)
	}
	done := u.ended(job.ID)
	out := u.output(job.ID)
	if done.Status != store.JobFailed || !strings.Contains(out, "is unhealthy") || !strings.Contains(out, "going back to nginx:1.27") {
		t.Fatalf("job = %+v\n%s", done, out)
	}
	var ran []string
	for _, r := range u.compose.runs {
		ran = append(ran, strings.Join(r, " "))
	}
	if want := []string{"pull app", "up -d --no-deps app", "up -d --no-deps --force-recreate app"}; !slices.Equal(ran, want) {
		t.Errorf("compose ran %v, want %v", ran, want)
	}
	if got := u.engine.all(); !slices.Contains(got, "POST /images/"+oldImage+"/tag") {
		t.Errorf("the old image was not put back: %v", got)
	}
	if after := u.check(t); after.RollbackImage != "" {
		t.Errorf("a failed update left a rollback: %+v", after)
	}
}

func TestAServiceWithoutAHealthcheckMustStayRunning(t *testing.T) {
	u := newUpdateRig(t)
	u.state.Lock()
	u.state.status = "Up 2 seconds"
	u.state.Unlock()
	job, err := u.update(u.check(t), false, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := u.ended(job.ID); done.Status != store.JobSucceeded || !strings.Contains(u.output(job.ID), "no healthcheck") {
		t.Errorf("job = %+v\n%s", done, u.output(job.ID))
	}
}

func TestATagUpdateEditsTheFileAndARollbackPutsItBack(t *testing.T) {
	u := newUpdateRig(t)
	u.registry.tags = []string{"1.27", "1.28"}
	info := u.check(t)
	if info.NewTag != "1.28" || info.MajorJump {
		t.Fatalf("check = %+v", info)
	}
	job, err := u.update(info, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := u.ended(job.ID); done.Status != store.JobSucceeded {
		t.Fatalf("job = %+v\n%s", done, u.output(job.ID))
	}
	if got := readText(filepath.Join(u.dir, "compose.yaml")); got != "services:\n  app:\n    image: nginx:1.28\n" {
		t.Errorf("file = %q", got)
	}
	backups, _ := filepath.Glob(filepath.Join(u.agentDir(), "backups", "web-*", "compose.yaml.*"))
	if len(backups) != 1 || readText(backups[0]) != updateCompose {
		t.Errorf("backups = %v", backups)
	}

	// Edited by hand since: a rollback would lose that edit, so it does not run.
	path := filepath.Join(u.dir, "compose.yaml")
	if err := os.WriteFile(path, []byte("services:\n  app:\n    image: nginx:1.28\n    # mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused, err := u.fleet.Rollback(context.Background(), JobRequest{HostID: u.host.ID, Project: "web", Dir: u.dir, Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if j := u.ended(refused.ID); j.Status != store.JobFailed || !strings.Contains(u.output(refused.ID), "has been changed since the update") {
		t.Errorf("rollback over an edit = %+v\n%s", j, u.output(refused.ID))
	}
	if err := os.WriteFile(path, []byte("services:\n  app:\n    image: nginx:1.28\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	back, err := u.fleet.Rollback(context.Background(), JobRequest{HostID: u.host.ID, Project: "web", Dir: u.dir, Service: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if j := u.ended(back.ID); j.Status != store.JobSucceeded {
		t.Fatalf("rollback = %+v\n%s", j, u.output(back.ID))
	}
	if got := readText(path); got != updateCompose {
		t.Errorf("file after the rollback = %q", got)
	}
}

func TestAFailedTagUpdatePutsTheFileBack(t *testing.T) {
	u := newUpdateRig(t)
	u.registry.tags = []string{"1.27", "1.28"}
	info := u.check(t)
	u.state.Lock()
	u.state.status = "Up 2 seconds (unhealthy)"
	u.state.Unlock()
	job, err := u.update(info, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := u.ended(job.ID); done.Status != store.JobFailed {
		t.Fatalf("job = %+v\n%s", done, u.output(job.ID))
	}
	if got := readText(filepath.Join(u.dir, "compose.yaml")); got != updateCompose {
		t.Errorf("the file was not put back: %q", got)
	}
}

func TestOnlyTheReviewedUpdateRuns(t *testing.T) {
	u := newUpdateRig(t)
	ctx := context.Background()
	info := u.check(t)

	if _, err := u.update(UpdateInfo{}, false, false); !errors.Is(err, ErrInvalid) {
		t.Errorf("no plan = %v", err)
	}
	if _, err := u.update(UpdateInfo{Plan: "bogus"}, false, false); !errors.Is(err, ErrChanged) {
		t.Errorf("another plan = %v", err)
	}
	// The registry moves on between the review and the update.
	u.registry.set("sha256:" + strings.Repeat("c", 64))
	if _, err := u.update(info, false, false); !errors.Is(err, ErrChanged) {
		t.Errorf("a registry that changed = %v", err)
	}
	// The plan for the tag is not one for the digest, and the other way round.
	u.registry.set(newDigest)
	if _, err := u.fleet.Update(ctx, JobRequest{HostID: u.host.ID, Project: "web", Dir: u.dir, Service: "app", Plan: info.Plan, UseTag: true}); !errors.Is(err, ErrChanged) {
		t.Errorf("a digest plan used for a tag = %v", err)
	}
	for name, service := range map[string]string{"another service": "db", "a flag": "--all", "none": ""} {
		if _, err := u.fleet.Update(ctx, JobRequest{HostID: u.host.ID, Project: "web", Dir: u.dir, Service: service, Plan: info.Plan}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s = %v", name, err)
		}
	}
	// Nothing differs: there is nothing to update.
	u.registry.set(oldDigest)
	current := u.check(t)
	if _, err := u.update(current, false, false); !errors.Is(err, ErrInvalid) {
		t.Errorf("an image that is current = %v", err)
	}
	if len(u.compose.runs) != 0 {
		t.Errorf("compose ran: %v", u.compose.runs)
	}
}

func TestAStackThatDiffersFromItsFilesNeedsConfirmationToUpdate(t *testing.T) {
	u := newUpdateRig(t)
	u.compose.mu.Lock()
	u.compose.drift = true
	u.compose.mu.Unlock()
	info := u.check(t)
	if _, err := u.update(info, false, false); !errors.Is(err, ErrConfirm) {
		t.Fatalf("drift, unconfirmed = %v", err)
	}
	job, err := u.update(info, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if done := u.ended(job.ID); done.Status != store.JobSucceeded {
		t.Errorf("job = %+v", done)
	}
}

func TestAServiceThatIsNotRunningIsNotUpdated(t *testing.T) {
	u := newUpdateRig(t)
	info := u.check(t)
	u.engine.mu.Lock()
	body := u.engine.containers
	u.engine.containers = func() string { return strings.Replace(body(), `"State":"running"`, `"State":"exited"`, 1) }
	u.engine.mu.Unlock()
	if _, err := u.update(info, false, false); !errors.Is(err, ErrInvalid) {
		t.Errorf("a stopped service = %v", err)
	}
	if got := u.check(t); got.Running || got.CanUpdate() {
		t.Errorf("check = %+v", got)
	}
}

func TestATagThatIsNotWrittenOnceInTheFilesIsNotEdited(t *testing.T) {
	u := newUpdateRig(t)
	if err := os.WriteFile(filepath.Join(u.dir, "compose.yaml"), []byte("services:\n  app:\n    image: ${IMAGE}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u.registry.tags = []string{"1.27", "1.28"}
	got := u.check(t)
	if got.NewTag != "1.28" || got.TagFile != "" || got.TagPlan != "" || !strings.Contains(got.Why, "by hand") {
		t.Errorf("check = %+v", got)
	}
}

func TestAnImagePinnedByDigestIsSkipped(t *testing.T) {
	u := newUpdateRig(t)
	u.compose.mu.Lock()
	u.compose.config = `{"name":"web","services":{"app":{"image":"nginx@` + oldDigest + `"}}}`
	u.compose.mu.Unlock()
	if err := os.WriteFile(filepath.Join(u.dir, "compose.yaml"), []byte("services:\n  app:\n    image: nginx@"+oldDigest+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u.fleet.ListAll(context.Background())
	if got := u.check(t); got.Status != "skipped" || !strings.Contains(got.Why, "pinned") || got.CanUpdate() {
		t.Errorf("check = %+v", got)
	}
}
