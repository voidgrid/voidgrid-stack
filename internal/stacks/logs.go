package stacks

import (
	"fmt"
	"strconv"
	"time"
)

// MaxTail is the most lines per container one request may ask for.
const MaxTail = 100000

// LogOptions say which lines of a stack's logs to read.
type LogOptions struct {
	Tail   int       // last lines per container; 0 means all
	Since  time.Time // zero means no bound
	Until  time.Time
	Follow bool
}

// LogArgs returns the compose arguments to read the stack's logs, or one
// service's. Every line carries Docker's timestamp. The service must be one the
// stack has: nothing a caller sends is passed on as it came.
func LogArgs(o LogOptions, service string, st Stack) ([]string, error) {
	if o.Tail < 0 || o.Tail > MaxTail {
		return nil, fmt.Errorf("%w: tail must be from 0 to %d", ErrInvalid, MaxTail)
	}
	if !o.Since.IsZero() && !o.Until.IsZero() && o.Until.Before(o.Since) {
		return nil, fmt.Errorf("%w: until is before since", ErrInvalid)
	}
	args := []string{"logs", "--no-color", "--timestamps"}
	if o.Follow {
		args = append(args, "--follow")
	}
	if o.Tail > 0 {
		args = append(args, "--tail", strconv.Itoa(o.Tail))
	}
	if !o.Since.IsZero() {
		args = append(args, "--since", o.Since.UTC().Format(time.RFC3339Nano))
	}
	if !o.Until.IsZero() {
		args = append(args, "--until", o.Until.UTC().Format(time.RFC3339Nano))
	}
	if service == "" {
		return args, nil
	}
	if err := checkService(service, st, true); err != nil {
		return nil, err
	}
	return append(args, service), nil
}
