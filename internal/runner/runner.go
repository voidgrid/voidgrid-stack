// Package runner runs the agent's jobs. A job belongs to the agent: it carries
// on if whoever asked goes away, and can be watched, again and again, from any
// position until it is forgotten.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/outbuf"
)

const (
	// OutputLimit is how much of a job's output is kept, at least.
	OutputLimit = 1 << 20
	// keepFinished is how many finished jobs are remembered.
	keepFinished = 50
	chunk        = 32 << 10
)

// ErrUnknown is a job this agent has no record of.
var ErrUnknown = errors.New("unknown job")

// BusyError is a refused start: the stack already has a job running.
type BusyError struct{ JobID string }

func (e *BusyError) Error() string { return "a job is already running for this stack: " + e.JobID }

// Exec does the work of a job, writing its output to out. It returns the exit
// status of what it ran, or an error if it could not run it.
type Exec func(ctx context.Context, out io.Writer) (int, error)

// Event is a piece of a job's output, or its end.
type Event struct {
	Offset int64
	Data   []byte
	Done   bool
	Exit   int
	Err    string
}

type job struct {
	out  *outbuf.Buffer
	key  string
	done bool
	exit int
	err  string
}

// Runner starts jobs and lets them be watched.
type Runner struct {
	mu       sync.Mutex
	jobs     map[string]*job
	running  map[string]string // stack key -> job ID
	finished []string          // IDs, oldest first
	nextID   func() (string, error)
}

// New returns a Runner. nextID makes the job IDs.
func New(nextID func() (string, error)) *Runner {
	return &Runner{jobs: map[string]*job{}, running: map[string]string{}, nextID: nextID}
}

// Start runs exec in the background, as the only job for key at that time. It is
// cut off after timeout.
func (r *Runner) Start(key string, timeout time.Duration, run Exec) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id, busy := r.running[key]; busy {
		return "", &BusyError{JobID: id}
	}
	id, err := r.nextID()
	if err != nil {
		return "", fmt.Errorf("new job ID: %w", err)
	}
	j := &job{out: outbuf.New(OutputLimit), key: key}
	r.jobs[id], r.running[key] = j, id
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		exit, err := run(ctx, j.out)
		r.mu.Lock()
		j.done, j.exit = true, exit
		if err != nil {
			j.err = err.Error()
		}
		delete(r.running, key)
		r.finished = append(r.finished, id)
		for len(r.finished) > keepFinished {
			delete(r.jobs, r.finished[0])
			r.finished = r.finished[1:]
		}
		r.mu.Unlock()
		j.out.Notify()
	}()
	return id, nil
}

// Watch sends the job's output from position from, and then its end, waiting for
// more while it runs. A job that has finished can be watched again.
func (r *Runner) Watch(ctx context.Context, id string, from int64, send func(Event) error) error {
	r.mu.Lock()
	j := r.jobs[id]
	r.mu.Unlock()
	if j == nil {
		return ErrUnknown
	}
	for {
		data, next, wait := j.out.Read(from, chunk)
		if len(data) > 0 {
			if err := send(Event{Offset: next - int64(len(data)), Data: data}); err != nil {
				return err
			}
			from = next
			continue
		}
		r.mu.Lock()
		done, exit, errText := j.done, j.exit, j.err
		r.mu.Unlock()
		if done {
			if data, _, _ := j.out.Read(from, 1); len(data) > 0 {
				continue // written just before it ended
			}
			return send(Event{Done: true, Exit: exit, Err: errText})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
}

// Running reports whether a job is running for the key.
func (r *Runner) Running(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, busy := r.running[key]
	return busy
}
