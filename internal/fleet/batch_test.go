package fleet

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/store"
)

func (u *updateRig) batch(t *testing.T) (Batch, error) {
	t.Helper()
	return u.fleet.StartBatch(context.Background(), "tester", []FileRef{u.ref}, nil)
}

// done waits for the batch to end.
func (u *updateRig) done(t *testing.T, id string) Batch {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, ok := u.fleet.BatchByID(id)
		if !ok {
			t.Fatal("the batch is gone")
		}
		if b.Status != BatchRunning {
			return b
		}
		if time.Now().After(deadline) {
			t.Fatalf("the batch did not end: %+v", b)
		}
	}
}

func TestABatchUpdatesWhatTheLastCheckFoundAndSaysSo(t *testing.T) {
	u := newUpdateRig(t)
	u.check(t)
	list, err := u.fleet.Available(context.Background())
	if err != nil || len(list) != 1 || len(list[0].Batchable()) != 1 {
		t.Fatalf("available = %+v, %v", list, err)
	}
	var audited []string
	b, err := u.fleet.StartBatch(context.Background(), "tester", []FileRef{u.ref}, func(j store.Job) { audited = append(audited, j.Service+" "+j.Action) })
	if err != nil {
		t.Fatal(err)
	}
	end := u.done(t, b.ID)
	if end.Status != BatchSucceeded || end.Ended == nil || len(end.Items) != 1 || end.Items[0].Status != ItemUpdated ||
		end.Items[0].Services[0].Status != ItemUpdated || end.Items[0].Services[0].Job == "" {
		t.Fatalf("batch = %+v", end)
	}
	if !slices.Equal(audited, []string{"app update"}) {
		t.Errorf("jobs reported = %v", audited)
	}
	var ran []string
	for _, r := range u.compose.runs {
		ran = append(ran, strings.Join(r, " "))
	}
	if want := []string{"pull app", "up -d --no-deps app"}; !slices.Equal(ran, want) {
		t.Errorf("compose ran %v, want %v", ran, want)
	}
	if all := u.fleet.Batches(); len(all) != 1 || all[0].ID != b.ID {
		t.Errorf("batches = %+v", all)
	}
}

func TestABatchTakesOnlyStacksThatWereCheckedAndHaveANewImage(t *testing.T) {
	u := newUpdateRig(t)
	ctx := context.Background()
	if _, err := u.batch(t); !errors.Is(err, ErrInvalid) {
		t.Errorf("a stack nobody checked = %v", err)
	}
	if _, err := u.fleet.StartBatch(ctx, "t", nil, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("no stacks = %v", err)
	}
	// Only a later tag: that is reviewed on its own.
	u.registry.set(oldDigest)
	if got := u.check(t); got.CanUpdate() || got.NewTag == "" {
		t.Fatalf("setup: %+v", got)
	}
	if _, err := u.batch(t); !errors.Is(err, ErrInvalid) {
		t.Errorf("a later tag only = %v", err)
	}
	if _, err := u.fleet.StartBatch(ctx, "t", []FileRef{u.ref, u.ref}, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("a stack twice = %v", err)
	}
}

func TestAServiceWhoseImageChangedSinceTheListIsSkipped(t *testing.T) {
	u := newUpdateRig(t)
	u.check(t)
	u.registry.set("sha256:" + strings.Repeat("c", 64)) // another image since
	b, err := u.batch(t)
	if err != nil {
		t.Fatal(err)
	}
	end := u.done(t, b.ID)
	svc := end.Items[0].Services[0]
	if end.Status != BatchSucceeded || end.Items[0].Status != ItemSkipped || svc.Status != ItemSkipped || !strings.Contains(svc.Reason, "changed since") {
		t.Fatalf("batch = %+v", end)
	}
	if len(u.compose.runs) != 0 {
		t.Errorf("compose ran: %v", u.compose.runs)
	}
}

func TestAStackThatDiffersFromItsFilesIsSkippedNotUpdated(t *testing.T) {
	u := newUpdateRig(t)
	u.check(t)
	u.compose.mu.Lock()
	u.compose.drift = true
	u.compose.mu.Unlock()
	b, err := u.batch(t)
	if err != nil {
		t.Fatal(err)
	}
	end := u.done(t, b.ID)
	if end.Status != BatchSucceeded || end.Items[0].Status != ItemSkipped || !strings.Contains(end.Items[0].Reason, "differs from its files") {
		t.Fatalf("batch = %+v", end)
	}
	if len(u.compose.runs) != 0 {
		t.Errorf("compose ran: %v", u.compose.runs)
	}
}

func TestABatchStopsWhenAnUpdateIsPutBack(t *testing.T) {
	u := newUpdateRig(t)
	u.check(t)
	u.state.Lock()
	u.state.status = "Up 3 seconds (unhealthy)"
	u.state.Unlock()
	b, err := u.batch(t)
	if err != nil {
		t.Fatal(err)
	}
	end := u.done(t, b.ID)
	if end.Status != BatchFailed || end.Items[0].Status != ItemFailed || end.Items[0].Services[0].Status != ItemFailed || end.Items[0].Services[0].Job == "" {
		t.Fatalf("batch = %+v", end)
	}
}

func TestOneBatchRunsAtATime(t *testing.T) {
	u := newUpdateRig(t)
	u.check(t)
	u.compose.gate = make(chan struct{})
	b, err := u.batch(t)
	if err != nil {
		t.Fatal(err)
	}
	u.check(t)
	if _, err := u.batch(t); !errors.Is(err, ErrBusy) {
		t.Errorf("a second batch = %v", err)
	}
	close(u.compose.gate)
	u.done(t, b.ID)
}

func TestStacksMarkedIngressGoLast(t *testing.T) {
	items := []BatchItem{{Project: "proxy", Ingress: true}, {Project: "a"}, {Project: "b"}, {Project: "edge", Ingress: true}, {Project: "c"}}
	ingressLast(items)
	var got []string
	for _, it := range items {
		got = append(got, it.Project)
	}
	if want := []string{"a", "b", "c", "proxy", "edge"}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

func TestTheIngressMarkIsKeptWithTheProfilesAndShownOnTheStack(t *testing.T) {
	r := newRig(t, "/srv/stacks")
	ctx := context.Background()
	r.fleet.ListAll(ctx)
	dir, project := "/srv/stacks/web", "web"
	if err := r.db.SetStackIngress(ctx, r.host.ID, dir, project, true); err != nil {
		t.Fatal(err)
	}
	if err := r.db.SetStackProfiles(ctx, r.host.ID, dir, project, []string{"debug"}); err != nil {
		t.Fatal(err)
	}
	list, _ := r.fleet.Stacks(ctx)
	if s := list[0].Stacks[0]; !s.Ingress || len(s.Profiles) != 1 {
		t.Fatalf("stack = %+v", s)
	}
	// Clearing the profiles keeps the mark, and clearing the mark with no profiles forgets the row.
	if err := r.db.SetStackProfiles(ctx, r.host.ID, dir, project, nil); err != nil {
		t.Fatal(err)
	}
	if list, _ = r.fleet.Stacks(ctx); !list[0].Stacks[0].Ingress || len(list[0].Stacks[0].Profiles) != 0 {
		t.Errorf("after clearing the profiles: %+v", list[0].Stacks[0])
	}
	if err := r.db.SetStackIngress(ctx, r.host.ID, dir, project, false); err != nil {
		t.Fatal(err)
	}
	if list, _ = r.fleet.Stacks(ctx); list[0].Stacks[0].Ingress {
		t.Error("the mark stayed")
	}
	marks, _ := r.db.StackIngress(ctx, r.host.ID)
	profiles, _ := r.db.StackProfiles(ctx, r.host.ID)
	if len(marks) != 0 || len(profiles) != 0 {
		t.Errorf("a row that chooses nothing was kept: %v %v", marks, profiles)
	}
}
