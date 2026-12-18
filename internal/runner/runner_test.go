package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newRunner() *Runner {
	var n atomic.Int32
	return New(func() (string, error) { return fmt.Sprintf("job%d", n.Add(1)), nil })
}

// watch collects a job's output and end.
func watch(t *testing.T, r *Runner, id string, from int64) (string, Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out strings.Builder
	var end Event
	err := r.Watch(ctx, id, from, func(e Event) error {
		if e.Done {
			end = e
		}
		out.Write(e.Data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String(), end
}

func TestAJobRunsToTheEndAndCanBeWatchedAgain(t *testing.T) {
	r := newRunner()
	id, err := r.Start("stack", time.Minute, func(_ context.Context, out io.Writer) (int, error) {
		_, err := io.WriteString(out, "one\ntwo\n")
		return 3, err
	})
	if err != nil {
		t.Fatal(err)
	}
	out, end := watch(t, r, id, 0)
	if out != "one\ntwo\n" || !end.Done || end.Exit != 3 {
		t.Errorf("watch = %q, %+v", out, end)
	}
	if again, _ := watch(t, r, id, 4); again != "two\n" {
		t.Errorf("from 4 = %q", again)
	}
	if err := r.Watch(context.Background(), "nope", 0, nil); !errors.Is(err, ErrUnknown) {
		t.Errorf("unknown job = %v", err)
	}
}

func TestOneJobPerStack(t *testing.T) {
	r := newRunner()
	gate := make(chan struct{})
	first, err := r.Start("a", time.Minute, func(context.Context, io.Writer) (int, error) { <-gate; return 0, nil })
	if err != nil {
		t.Fatal(err)
	}
	var busy *BusyError
	if _, err := r.Start("a", time.Minute, nil); !errors.As(err, &busy) || busy.JobID != first {
		t.Errorf("second job on the same stack = %v", err)
	}
	other, err := r.Start("b", time.Minute, func(context.Context, io.Writer) (int, error) { return 0, nil })
	if err != nil {
		t.Fatalf("another stack: %v", err)
	}
	watch(t, r, other, 0)
	close(gate)
	watch(t, r, first, 0)
	// Once finished the stack is free again. The goroutine ends the job under the
	// lock, after the watcher saw the end, so allow it a moment.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := r.Start("a", time.Minute, func(context.Context, io.Writer) (int, error) { return 0, nil })
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stack stayed busy: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWatchingFollowsALiveJobAndStopsWithItsContext(t *testing.T) {
	r := newRunner()
	step := make(chan struct{})
	id, err := r.Start("a", time.Minute, func(_ context.Context, out io.Writer) (int, error) {
		for _, s := range []string{"1", "2"} {
			<-step
			if _, err := io.WriteString(out, s); err != nil {
				return 1, err
			}
		}
		<-step
		return 0, errors.New("could not finish")
	})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan Event, 10)
	go func() {
		if err := r.Watch(context.Background(), id, 0, func(e Event) error { got <- e; return nil }); err != nil {
			t.Error(err)
		}
	}()
	for _, want := range []string{"1", "2"} {
		step <- struct{}{}
		if e := <-got; string(e.Data) != want {
			t.Errorf("live piece = %q, want %q", e.Data, want)
		}
	}
	step <- struct{}{}
	if e := <-got; !e.Done || e.Err != "could not finish" {
		t.Errorf("end = %+v", e)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	idle, err := r.Start("z", time.Minute, func(ctx context.Context, _ io.Writer) (int, error) { <-ctx.Done(); return 0, nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Watch(ctx, idle, 0, func(Event) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled watch = %v", err)
	}
}

func TestATimedOutJobIsStopped(t *testing.T) {
	r := newRunner()
	id, err := r.Start("a", 20*time.Millisecond, func(ctx context.Context, _ io.Writer) (int, error) {
		<-ctx.Done()
		return -1, ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, end := watch(t, r, id, 0); end.Err == "" {
		t.Errorf("end = %+v", end)
	}
}
