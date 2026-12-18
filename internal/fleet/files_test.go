package fleet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-stack/internal/store"
)

// readText reads one of the test's own files.
func readText(path string) string {
	b, err := os.ReadFile(path) //nolint:gosec // a path in the test's temporary directory
	if err != nil {
		return err.Error()
	}
	return string(b)
}

const composeText = "services:\n  app:\n    image: nginx\n"

// fileRig is a rig whose running stack has real files.
func fileRig(t *testing.T) (*rig, string, FileRef) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "web")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"compose.yaml": composeText, ".env": "A=1\n"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // a mode other than the default is what the save must keep
			t.Fatal(err)
		}
	}
	r := newRigAt(t, dir, root)
	r.fleet.ListAll(context.Background())
	return r, dir, FileRef{HostID: r.host.ID, Project: "web", Dir: dir, File: "compose.yaml"}
}

func TestFilesAreListedAndReadByName(t *testing.T) {
	r, dir, ref := fileRig(t)
	ctx := context.Background()
	files, err := r.fleet.Files(ctx, ref)
	if err != nil || len(files) != 2 || files[0].Name != "compose.yaml" || files[0].Kind != "compose" || files[1].Name != ".env" || !files[1].Editable {
		t.Fatalf("files = %+v, %v", files, err)
	}
	c, err := r.fleet.File(ctx, ref)
	if err != nil || c.Content != composeText || c.Hash == "" {
		t.Errorf("file = %+v, %v", c, err)
	}
	for _, name := range []string{"../etc/passwd", "/etc/passwd", "other.yaml", dir + "/compose.yaml", ""} {
		bad := ref
		bad.File = name
		if _, err := r.fleet.File(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("reading %q = %v", name, err)
		}
	}
}

func TestAPreviewShowsTheDiffAndWhatAnApplyWouldDo(t *testing.T) {
	r, _, ref := fileRig(t)
	ctx := context.Background()
	same, err := r.fleet.PreviewFile(ctx, ref, composeText)
	if err != nil || same.Diff != "" || len(same.Changed()) != 0 || same.NeedsConfirmation {
		t.Errorf("no change = %+v, %v", same, err)
	}
	pv, err := r.fleet.PreviewFile(ctx, ref, composeText+"# NEW\n")
	if err != nil || !strings.Contains(pv.Diff, "+# NEW") || strings.Join(pv.Changed(), ",") != "app" || pv.Plan == "" {
		t.Fatalf("a change = %+v, %v", pv, err)
	}
	if pv.Services[0].Change != "recreate" || pv.Services[0].Drifted || pv.NeedsConfirmation {
		t.Errorf("services = %+v", pv.Services)
	}
	if pv.Plan == same.Plan {
		t.Error("the plan is the same with and without a change")
	}
	if rep := r.compose.hashed[len(r.compose.hashed)-1]; rep == nil || rep.Env || !strings.HasSuffix(rep.Path, "compose.yaml") {
		t.Errorf("compose was asked about %+v", rep)
	}
	bad, err := r.fleet.PreviewFile(ctx, ref, "BROKEN")
	if err != nil || !strings.Contains(bad.Error, "could not find expected") || bad.Plan != "" {
		t.Errorf("a broken file = %+v, %v", bad, err)
	}
	env := ref
	env.File = ".env"
	if _, err := r.fleet.PreviewFile(ctx, env, "A=2\n"); err != nil {
		t.Fatal(err)
	}
	if rep := r.compose.hashed[len(r.compose.hashed)-1]; rep == nil || !rep.Env {
		t.Errorf("an env file was not given as one: %+v", rep)
	}
}

func TestWarningsNeedConfirmation(t *testing.T) {
	r, _, ref := fileRig(t)
	ctx := context.Background()
	pv, err := r.fleet.PreviewFile(ctx, ref, composeText+"# NEW ${UNSET}\n")
	if err != nil || !pv.NeedsConfirmation || strings.Join(pv.Unset, ",") != "UNSET" {
		t.Errorf("an unset variable = %+v, %v", pv, err)
	}
	r.compose.drift = true // the files on disk already differ from what runs
	pv, err = r.fleet.PreviewFile(ctx, ref, "")
	if err != nil || !pv.NeedsConfirmation || !pv.Services[0].Drifted || pv.Services[0].Change != "recreate" {
		t.Errorf("drift = %+v, %v", pv, err)
	}
}

func TestASaveKeepsACopyAndRefusesWhatChangedOrCannotBeRead(t *testing.T) {
	r, dir, ref := fileRig(t)
	ctx := context.Background()
	c, err := r.fleet.File(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.fleet.SaveFile(ctx, ref, "BROKEN", c.Hash); !errors.Is(err, ErrInvalid) {
		t.Errorf("a file compose rejects = %v", err)
	}
	if _, err := r.fleet.SaveFile(ctx, ref, composeText, "stale"); !errors.Is(err, ErrChanged) {
		t.Errorf("a stale hash = %v", err)
	}
	if _, err := r.fleet.SaveFile(ctx, ref, "\xff\xfe", c.Hash); !errors.Is(err, ErrInvalid) {
		t.Errorf("not text = %v", err)
	}
	if got := readText(filepath.Join(dir, "compose.yaml")); got != composeText {
		t.Fatalf("a refused save changed the file: %q", got)
	}
	next := composeText + "# NEW\n"
	hash, err := r.fleet.SaveFile(ctx, ref, next, c.Hash)
	if err != nil || hash == c.Hash {
		t.Fatalf("save = %q, %v", hash, err)
	}
	if got := readText(filepath.Join(dir, "compose.yaml")); got != next {
		t.Errorf("file = %q", got)
	}
	info, err := os.Stat(filepath.Join(dir, "compose.yaml"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v", info, err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".vgst-*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	copies, _ := filepath.Glob(filepath.Join(r.agentDir(), "backups", "*", "compose.yaml.*"))
	if len(copies) != 1 {
		t.Fatalf("copies = %v", copies)
	}
	if got := readText(copies[0]); got != composeText {
		t.Errorf("the copy holds %q", got)
	}
	if info, _ := os.Stat(copies[0]); info.Mode().Perm() != 0o600 {
		t.Errorf("copy mode = %v", info.Mode())
	}
	if _, err := r.fleet.SaveFile(ctx, ref, next, hash); err != nil {
		t.Errorf("saving the same content = %v", err)
	}
	if again, _ := filepath.Glob(filepath.Join(r.agentDir(), "backups", "*", "compose.yaml.*")); len(again) != 1 {
		t.Errorf("a save of nothing made a copy: %v", again)
	}
}

func TestOnlyTheReviewedPlanIsApplied(t *testing.T) {
	r, dir, ref := fileRig(t)
	ctx := context.Background()
	c, _ := r.fleet.File(ctx, ref)
	next := composeText + "# NEW\n"
	pv, err := r.fleet.PreviewFile(ctx, ref, next)
	if err != nil {
		t.Fatal(err)
	}
	req := JobRequest{HostID: r.host.ID, Project: "web", Dir: dir, Actor: "tester", Plan: pv.Plan}

	stale := req
	stale.Plan = "not-the-plan"
	if _, err := r.fleet.SaveAndApply(ctx, ref, next, c.Hash, stale); !errors.Is(err, ErrChanged) {
		t.Errorf("another plan = %v", err)
	}
	if got := readText(filepath.Join(dir, "compose.yaml")); got != composeText {
		t.Error("a plan that was not the reviewed one still saved the file")
	}
	if len(r.compose.runs) != 0 {
		t.Errorf("compose ran: %v", r.compose.runs)
	}

	job, err := r.fleet.SaveAndApply(ctx, ref, next, c.Hash, req)
	if err != nil {
		t.Fatal(err)
	}
	done := r.ended(job.ID)
	args, _ := r.compose.last()
	if done.Status != store.JobSucceeded || done.Action != "apply" || strings.Join(args, " ") != "up -d --no-deps app" {
		t.Errorf("job = %+v, ran %v", done, args)
	}
	if got := readText(filepath.Join(dir, "compose.yaml")); got != next {
		t.Errorf("file = %q", got)
	}
}

func TestAnApplyNeedsItsPlanAndItsConfirmation(t *testing.T) {
	r, dir, _ := fileRig(t)
	ctx := context.Background()
	req := JobRequest{HostID: r.host.ID, Project: "web", Dir: dir, Actor: "tester"}
	if _, err := r.fleet.Apply(ctx, req); !errors.Is(err, ErrChanged) {
		t.Errorf("no plan = %v", err)
	}
	pv, err := r.fleet.PreviewFile(ctx, FileRef{HostID: r.host.ID, Project: "web", Dir: dir}, "")
	if err != nil {
		t.Fatal(err)
	}
	req.Plan = pv.Plan
	if _, err := r.fleet.Apply(ctx, req); !errors.Is(err, ErrInvalid) {
		t.Errorf("nothing differs = %v", err)
	}

	r.compose.drift = true
	pv, err = r.fleet.PreviewFile(ctx, FileRef{HostID: r.host.ID, Project: "web", Dir: dir}, "")
	if err != nil || len(pv.Changed()) != 1 {
		t.Fatalf("drift = %+v, %v", pv, err)
	}
	req.Plan = pv.Plan
	if _, err := r.fleet.Apply(ctx, req); !errors.Is(err, ErrConfirm) {
		t.Errorf("drift without confirmation = %v", err)
	}
	if len(r.compose.runs) != 0 {
		t.Errorf("compose ran: %v", r.compose.runs)
	}
	req.Confirmed = true
	job, err := r.fleet.Apply(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	r.ended(job.ID)
	if args, _ := r.compose.last(); strings.Join(args, " ") != "up -d --no-deps app" {
		t.Errorf("ran %v", args)
	}

	r.compose.drift = false // the files changed after the plan was made
	if _, err := r.fleet.Apply(ctx, req); !errors.Is(err, ErrChanged) {
		t.Errorf("a plan the stack has moved on from = %v", err)
	}
}

func TestAFileOutsideTheStacksDirectoryCannotBeWritten(t *testing.T) {
	r, dir, ref := fileRig(t)
	ctx := context.Background()
	outside := filepath.Join(t.TempDir(), "elsewhere.env")
	if err := os.WriteFile(outside, []byte("X=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The stack's .env is a symlink to a file in another place.
	if err := os.Remove(filepath.Join(dir, ".env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, ".env")); err != nil {
		t.Fatal(err)
	}
	files, err := r.fleet.Files(ctx, ref)
	if err != nil || len(files) != 2 || files[1].Name != filepath.Join(dir, ".env") || files[1].Editable {
		t.Fatalf("files = %+v, %v", files, err)
	}
	env := ref
	env.File = files[1].Name
	if _, err := r.fleet.File(ctx, env); !errors.Is(err, ErrInvalid) {
		t.Errorf("reading it = %v", err)
	}
	if _, err := r.fleet.SaveFile(ctx, env, "X=2\n", "anything"); !errors.Is(err, ErrInvalid) {
		t.Errorf("writing it = %v", err)
	}
	if got := readText(outside); got != "X=1\n" {
		t.Errorf("the file outside was written: %q", got)
	}
}

func TestRemovingAServiceFromTheFilesIsPlannedConfirmedAndDone(t *testing.T) {
	r, dir, ref := fileRig(t)
	ctx := context.Background()
	r.compose.defined = []string{"other"} // the files no longer define app, which runs
	pv, err := r.fleet.PreviewFile(ctx, FileRef{HostID: r.host.ID, Project: "web", Dir: dir}, "")
	if err != nil || !pv.NeedsConfirmation {
		t.Fatalf("preview = %+v, %v", pv, err)
	}
	var removed []string
	for _, s := range pv.Services {
		if s.Change == "remove" {
			removed = append(removed, s.Name)
		}
	}
	if strings.Join(removed, ",") != "app" {
		t.Fatalf("services = %+v", pv.Services)
	}
	req := JobRequest{HostID: r.host.ID, Project: "web", Dir: dir, Actor: "tester", Plan: pv.Plan}
	if _, err := r.fleet.Apply(ctx, req); !errors.Is(err, ErrConfirm) {
		t.Errorf("a removal without confirmation = %v", err)
	}
	req.Confirmed = true
	job, err := r.fleet.Apply(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if done := r.ended(job.ID); done.Status != store.JobSucceeded {
		t.Fatalf("job = %+v", done)
	}
	if len(r.compose.runs) != 0 {
		t.Errorf("compose ran: %v", r.compose.runs)
	}
	// By ID, through the Engine, and never with the flag that removes volumes.
	want := []string{"POST /containers/abc123def4567890/stop", "DELETE /containers/abc123def4567890"}
	if got := r.engine.all(); !slices.Equal(got, want) {
		t.Errorf("the Engine was asked %v, want %v", got, want)
	}
	if _, out, _, err := r.fleet.Output(ctx, job.ID, 0); err != nil || !strings.Contains(out, "removing container web-app-1") {
		t.Errorf("output = %q, %v", out, err)
	}
	_ = ref
}

func TestAContainerFromAnotherComposeIsNotCalledDrift(t *testing.T) {
	r, dir, _ := fileRig(t)
	ctx := context.Background()
	r.compose.drift = true
	r.compose.version = "6.0.0" // the containers say 5.8.1
	pv, err := r.fleet.PreviewFile(ctx, FileRef{HostID: r.host.ID, Project: "web", Dir: dir}, "")
	if err != nil || pv.NeedsConfirmation || len(pv.Changed()) != 0 || pv.Services[0].Foreign != "5.8.1" {
		t.Errorf("preview = %+v, %v", pv, err)
	}
}
