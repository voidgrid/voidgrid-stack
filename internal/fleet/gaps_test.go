package fleet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

func inodeOf(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no inode on this system")
	}
	return st.Ino
}

func TestAKeptCopyCanBeListedReadAndRestoredWithASave(t *testing.T) {
	r, dir, ref := fileRig(t)
	ctx := context.Background()
	if list, err := r.fleet.Backups(ctx, ref); err != nil || len(list) != 0 {
		t.Fatalf("copies before any save = %v, %v", list, err)
	}
	hash := ""
	if c, err := r.fleet.File(ctx, ref); err == nil {
		hash = c.Hash
	}
	second := composeText + "# ONE\n"
	third := composeText + "# TWO\n"
	for _, content := range []string{second, third} {
		var err error
		if hash, err = r.fleet.SaveFile(ctx, ref, content, hash); err != nil {
			t.Fatal(err)
		}
	}
	list, err := r.fleet.Backups(ctx, ref)
	if err != nil || len(list) != 2 || list[0].ID <= list[1].ID || list[0].Time.IsZero() || list[0].Size != int64(len(second)) {
		t.Fatalf("copies = %+v, %v", list, err)
	}
	// Another file's copies, and a name that merely begins like this file's, are not its copies.
	backups, _ := filepath.Glob(filepath.Join(r.agentDir(), "backups", "*"))
	if err := os.WriteFile(filepath.Join(backups[0], "compose.yaml.old.20260101T000000.000000000Z"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if again, _ := r.fleet.Backups(ctx, ref); len(again) != 2 {
		t.Errorf("a stray file was listed: %+v", again)
	}

	oldest, err := r.fleet.Backup(ctx, ref, list[1].ID)
	if err != nil || oldest.Content != composeText {
		t.Fatalf("the oldest copy = %+v, %v", oldest, err)
	}
	for _, id := range []string{"../../x", "", "compose.yaml.20260101T000000.000000000Z", "20260101T000000.000000000Z/../x"} {
		if _, err := r.fleet.Backup(ctx, ref, id); !errors.Is(err, ErrInvalid) {
			t.Errorf("reading the copy %q = %v", id, err)
		}
	}
	if _, err := r.fleet.Backup(ctx, ref, "20200101T000000.000000000Z"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a copy that is not there = %v", err)
	}

	// Restoring is a save of the copy's content, which keeps a copy of what it replaces.
	if _, err := r.fleet.SaveFile(ctx, ref, oldest.Content, hash); err != nil {
		t.Fatal(err)
	}
	if got := readText(filepath.Join(dir, "compose.yaml")); got != composeText {
		t.Errorf("after restoring: %q", got)
	}
	if after, _ := r.fleet.Backups(ctx, ref); len(after) != 3 {
		t.Errorf("copies after restoring = %d, want 3", len(after))
	}
}

func TestASaveIsRefusedWhileAJobRunsOnTheStack(t *testing.T) {
	r, _, ref := fileRig(t)
	ctx := context.Background()
	c, err := r.fleet.File(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	r.compose.gate = make(chan struct{})
	job, err := r.fleet.StartJob(ctx, JobRequest{HostID: ref.HostID, Project: ref.Project, Dir: ref.Dir, Action: stacks.ActionUp, Actor: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.fleet.SaveFile(ctx, ref, composeText+"# NEW\n", c.Hash); !errors.Is(err, ErrBusy) {
		t.Errorf("a save during a job = %v", err)
	}
	if got := readText(filepath.Join(ref.Dir, "compose.yaml")); got != composeText {
		t.Errorf("a refused save changed the file: %q", got)
	}
	close(r.compose.gate)
	if j := r.ended(job.ID); j.Status != store.JobSucceeded {
		t.Fatalf("job = %+v", j)
	}
	if _, err := r.fleet.SaveFile(ctx, ref, composeText+"# NEW\n", c.Hash); err != nil {
		t.Errorf("a save after the job = %v", err)
	}
}

func TestAFileAContainerMountsIsWrittenInPlaceAndOthersAreReplaced(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "web")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"compose.yaml": composeText, ".env": "A=1\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mounted := filepath.Join(dir, ".env")
	engine := &engineLog{}
	engine.containers = func() string {
		return fmt.Sprintf(`[{"Id":"abc123def4567890","Names":["/web-app-1"],"Image":"nginx","State":"running","Status":"Up 1 hour","Mounts":[
			{"Type":"bind","Source":%q,"Destination":"/app/.env"},{"Type":"volume","Source":"/var/lib/x","Destination":"/data"}],"Labels":{
			"com.docker.compose.project":"web","com.docker.compose.service":"app","com.docker.compose.config-hash":"h-old",
			"com.docker.compose.version":"5.8.1","com.docker.compose.project.working_dir":%q}}]`, mounted, dir)
	}
	r := newRigWith(t, dir, engine, nil, root)
	ctx := context.Background()
	r.fleet.ListAll(ctx)

	save := func(name, content string) {
		t.Helper()
		ref := FileRef{HostID: r.host.ID, Project: "web", Dir: dir, File: name}
		c, err := r.fleet.File(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.fleet.SaveFile(ctx, ref, content, c.Hash); err != nil {
			t.Fatal(err)
		}
	}
	envBefore, composeBefore := inodeOf(t, mounted), inodeOf(t, filepath.Join(dir, "compose.yaml"))
	save(".env", "A=2\n")
	save("compose.yaml", composeText+"# NEW\n")
	if got := readText(mounted); got != "A=2\n" {
		t.Errorf(".env = %q", got)
	}
	if inodeOf(t, mounted) != envBefore {
		t.Error("a file a container has mounted got a new inode: the container would keep the old file")
	}
	if inodeOf(t, filepath.Join(dir, "compose.yaml")) == composeBefore {
		t.Error("a file nothing mounts was not replaced atomically")
	}
	if info, _ := os.Stat(mounted); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
}

func TestAStackShowsHowManyUpdatesWereFoundWhenLastChecked(t *testing.T) {
	u := newUpdateRig(t)
	ctx := context.Background()
	count := func() int {
		t.Helper()
		list, err := u.fleet.Stacks(ctx)
		if err != nil || len(list) != 1 || len(list[0].Stacks) != 1 {
			t.Fatalf("stacks = %+v, %v", list, err)
		}
		return list[0].Stacks[0].UpdatesAvailable
	}
	if n := count(); n != 0 {
		t.Fatalf("before any check = %d", n)
	}
	u.check(t)
	if n := count(); n != 1 {
		t.Errorf("after a check that found a moved tag = %d, want 1", n)
	}

	// Nothing newer, no later tag.
	u.registry.set(oldDigest)
	u.registry.mu.Lock()
	u.registry.tags = []string{"1.27"}
	u.registry.mu.Unlock()
	u.check(t)
	if n := count(); n != 0 {
		t.Errorf("after a check that found nothing = %d", n)
	}

	// A result is not shown for ever.
	m := map[string]availability{availKey("h", "/d", "p"): {count: 2, at: time.Now().Add(-2 * staleAfter)}}
	if n := availableFor(m, store.Host{ID: "h"}, stacks.Stack{Dir: "/d", Project: "p"}, time.Now()); n != 0 {
		t.Errorf("a stale result = %d", n)
	}
	m[availKey("h", "/d", "p")] = availability{count: 2, at: time.Now()}
	if n := availableFor(m, store.Host{ID: "h"}, stacks.Stack{Dir: "/d", Project: "p"}, time.Now()); n != 2 {
		t.Errorf("a fresh result = %d", n)
	}
}

func TestAJobMakesTheStackBeCheckedAgain(t *testing.T) {
	u := newUpdateRig(t)
	ctx := context.Background()
	u.check(t) // the moved tag: one update
	u.compose.gate = make(chan struct{})
	job, err := u.fleet.StartJob(ctx, JobRequest{HostID: u.host.ID, Project: "web", Dir: u.dir, Action: stacks.ActionStop, Actor: "t"})
	if err != nil {
		t.Fatal(err)
	}
	list, _ := u.fleet.Stacks(ctx)
	if n := list[0].Stacks[0].UpdatesAvailable; n != 0 {
		t.Errorf("while a job changes the stack the old result is shown: %d", n)
	}
	close(u.compose.gate)
	u.ended(job.ID)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if list, _ = u.fleet.Stacks(ctx); list[0].Stacks[0].UpdatesAvailable == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stack was not checked again after the job")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
