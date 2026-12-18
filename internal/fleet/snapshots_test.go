package fleet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

const (
	appLogs   = "/containers/abc123def4567890/logs"
	appInfo   = "/containers/abc123def4567890/json"
	jsonFile  = `{"Config":{"Tty":false},"HostConfig":{"LogConfig":{"Type":"json-file"}}}`
	logsText1 = "2026-12-18T10:00:00.000000000Z listening on :80\n"
	logsText2 = "2026-12-18T10:00:01.000000000Z ERROR something broke\n"
)

// snapRig is a stack with real files whose container has logs.
func snapRig(t *testing.T, info string) (*rig, FileRef) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "web")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(composeText), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := &engineLog{routes: map[string]string{
		appInfo: info,
		appLogs: frame(1, logsText1) + frame(2, logsText2),
	}}
	r := newRigWith(t, dir, engine, nil, filepath.Dir(dir))
	r.fleet.ListAll(context.Background())
	return r, FileRef{HostID: r.host.ID, Project: "web", Dir: dir}
}

func (r *rig) run(t *testing.T, ref FileRef, action string) string {
	t.Helper()
	req := r.request(stacks.Action(action), "")
	req.Dir = ref.Dir
	job, err := r.fleet.StartJob(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if done := r.ended(job.ID); done.Status != store.JobSucceeded {
		t.Fatalf("%s = %+v", action, done)
	}
	_, out, _, _ := r.fleet.Output(context.Background(), job.ID, 0)
	return out
}

func TestLogsAreKeptBeforeDownAndRead(t *testing.T) {
	r, ref := snapRig(t, jsonFile)
	ctx := context.Background()
	out := r.run(t, ref, "down")
	if !strings.Contains(out, "kept the last lines of the logs of web-app-1") {
		t.Errorf("output = %q", out)
	}
	list, err := r.fleet.Snapshots(ctx, ref)
	if err != nil || len(list) != 1 || list[0].Service != "app" || list[0].Container != "web-app-1" || list[0].Reason != "down" {
		t.Fatalf("snapshots = %+v, %v", list, err)
	}
	info, text, err := r.fleet.Snapshot(ctx, ref, list[0].ID, "", 0)
	if err != nil || text != logsText1+logsText2 || info.ID != list[0].ID {
		t.Errorf("read = %q, %+v, %v", text, info, err)
	}
	if _, text, _ := r.fleet.Snapshot(ctx, ref, list[0].ID, "error", 0); text != logsText2 {
		t.Errorf("filtered = %q", text)
	}
	if _, text, _ := r.fleet.Snapshot(ctx, ref, list[0].ID, "", 1); text != logsText2 {
		t.Errorf("tail = %q", text)
	}
	files, _ := filepath.Glob(filepath.Join(r.agentDir(), "logs", "web-*", "*"))
	if len(files) != 1 {
		t.Fatalf("files = %v", files)
	}
	if info, _ := os.Stat(files[0]); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode().Perm())
	}
}

func TestEveryActionThatRemovesContainersKeepsTheirLogs(t *testing.T) {
	r, ref := snapRig(t, jsonFile)
	r.run(t, ref, "redeploy")
	list, _ := r.fleet.Snapshots(context.Background(), ref)
	if len(list) != 1 || list[0].Reason != "redeploy" {
		t.Errorf("after redeploy: %+v", list)
	}
	// Stopping and restarting keep the container, so they keep nothing.
	r.run(t, ref, "stop")
	r.run(t, ref, "restart")
	r.run(t, ref, "pull")
	if again, _ := r.fleet.Snapshots(context.Background(), ref); len(again) != 1 {
		t.Errorf("stop, restart and pull kept logs: %+v", again)
	}
}

func TestAContainerWithNoLogsIsSaidSoAndTheJobGoesOn(t *testing.T) {
	r, ref := snapRig(t, `{"Config":{"Tty":false},"HostConfig":{"LogConfig":{"Type":"none"}}}`)
	out := r.run(t, ref, "down")
	if !strings.Contains(out, "keeps no logs") {
		t.Errorf("output = %q", out)
	}
	if list, _ := r.fleet.Snapshots(context.Background(), ref); len(list) != 0 {
		t.Errorf("snapshots = %+v", list)
	}
	if args, _ := r.compose.last(); strings.Join(args, " ") != "down" {
		t.Errorf("the job did not go on: %v", args)
	}
}

func TestOnlyKeptLogsOfTheStackAreRead(t *testing.T) {
	r, ref := snapRig(t, jsonFile)
	r.run(t, ref, "down")
	for _, id := range []string{"../../x", "", "nope.log", "20261218T100000.000000000Z~app~web-app-1~down.log"} {
		if _, _, err := r.fleet.Snapshot(context.Background(), ref, id, "", 0); !errors.Is(err, ErrInvalid) {
			t.Errorf("Snapshot(%q) = %v", id, err)
		}
	}
	other := ref
	other.Dir = "/etc"
	if _, err := r.fleet.Snapshots(context.Background(), other); !errors.Is(err, ErrNoStack) {
		t.Errorf("a stack outside the directories = %v", err)
	}
}

func TestTheLogsOfAnUpdateThatFailedAreKept(t *testing.T) {
	u := newUpdateRig(t)
	u.engine.mu.Lock()
	u.engine.routes = map[string]string{
		"/containers/abc123def4567890/json": jsonFile,
		"/containers/abc123def4567890/logs": frame(1, logsText1),
	}
	u.engine.mu.Unlock()
	info := u.check(t)
	u.state.Lock()
	u.state.status = "Up 3 seconds (unhealthy)"
	u.state.Unlock()
	job, err := u.update(info, false, false)
	if err != nil {
		t.Fatal(err)
	}
	u.ended(job.ID)
	list, err := u.fleet.Snapshots(context.Background(), u.ref)
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]bool{}
	for _, sn := range list {
		reasons[sn.Reason] = true
	}
	if !reasons["update"] || !reasons["update-failed"] {
		t.Errorf("kept for %v, want update and update-failed", reasons)
	}
}
