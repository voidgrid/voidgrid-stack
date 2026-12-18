// Package snapshots keeps the last lines of a container's logs from before it
// is removed or recreated, on the agent's host. Docker keeps logs only as long
// as the container.
package snapshots

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// What is kept: the last lines of each container, up to a size; the newest few
// per container; and a size for the whole stack, above which the oldest go.
const (
	MaxLines     = 2000
	MaxBytes     = 1 << 20
	PerContainer = 5
	PerStack     = 50 << 20
)

// Why a snapshot was taken.
const (
	ReasonDown         = "down"
	ReasonRedeploy     = "redeploy"
	ReasonUp           = "up"
	ReasonApply        = "apply"
	ReasonUpdate       = "update"
	ReasonUpdateFailed = "update-failed"
	ReasonRollback     = "rollback"
)

const (
	timeLayout = "20060102T150405.000000000Z"
	sep        = "~"
	suffix     = ".log"
)

var word = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// ErrInvalid is a snapshot that could not be named.
var ErrInvalid = errors.New("invalid snapshot")

// Snapshot is the kept logs of one container.
type Snapshot struct {
	ID        string
	Service   string
	Container string
	Reason    string
	At        time.Time
	Size      int64
}

// Store keeps snapshots in directories, one per stack, below Root.
type Store struct{ Root string }

func id(sn Snapshot) string {
	return strings.Join([]string{sn.At.UTC().Format(timeLayout), sn.Service, sn.Container, sn.Reason}, sep) + suffix
}

func parse(name string) (Snapshot, bool) {
	base, ok := strings.CutSuffix(name, suffix)
	if !ok {
		return Snapshot{}, false
	}
	parts := strings.Split(base, sep)
	if len(parts) != 4 {
		return Snapshot{}, false
	}
	at, err := time.Parse(timeLayout, parts[0])
	if err != nil || !word.MatchString(parts[1]) || !word.MatchString(parts[2]) || !word.MatchString(parts[3]) {
		return Snapshot{}, false
	}
	return Snapshot{ID: name, At: at, Service: parts[1], Container: parts[2], Reason: parts[3]}, true
}

func (s Store) dir(stack string) (string, error) {
	if !word.MatchString(stack) {
		return "", fmt.Errorf("%w: stack name %q", ErrInvalid, stack)
	}
	return filepath.Join(s.Root, stack), nil
}

// Save keeps content as the snapshot, then drops what is over the limits.
func (s Store) Save(stack string, sn Snapshot, content []byte) error {
	dir, err := s.dir(stack)
	if err != nil {
		return err
	}
	sn.ID = id(sn)
	if _, ok := parse(sn.ID); !ok {
		return fmt.Errorf("%w: %q", ErrInvalid, sn.ID)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, sn.ID), content, 0o600); err != nil {
		return err
	}
	return s.prune(dir)
}

// List returns the stack's snapshots, newest first.
func (s Store) List(stack string) ([]Snapshot, error) {
	dir, err := s.dir(stack)
	if err != nil {
		return nil, err
	}
	return list(dir)
}

func list(dir string) ([]Snapshot, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, e := range entries {
		sn, ok := parse(e.Name())
		if !ok || !e.Type().IsRegular() {
			continue
		}
		if info, err := e.Info(); err == nil {
			sn.Size = info.Size()
			out = append(out, sn)
		}
	}
	slices.SortFunc(out, func(a, b Snapshot) int { return strings.Compare(b.ID, a.ID) })
	return out, nil
}

// Read returns a snapshot's content. Only a name from List is accepted.
func (s Store) Read(stack, name string) ([]byte, error) {
	dir, err := s.dir(stack)
	if err != nil {
		return nil, err
	}
	if _, ok := parse(name); !ok {
		return nil, fmt.Errorf("%w: %q", ErrInvalid, name)
	}
	return os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // the name was parsed: no separators, a known shape
}

func (s Store) prune(dir string) error {
	all, err := list(dir) // newest first
	if err != nil {
		return err
	}
	var gone []Snapshot
	seen := map[string]int{}
	var kept []Snapshot
	for _, sn := range all {
		key := sn.Service + sep + sn.Container
		if seen[key]++; seen[key] > PerContainer {
			gone = append(gone, sn)
		} else {
			kept = append(kept, sn)
		}
	}
	var total int64
	for _, sn := range kept {
		total += sn.Size
	}
	for i := len(kept) - 1; i > 0 && total > PerStack; i-- { // the newest always stays
		total -= kept[i].Size
		gone = append(gone, kept[i])
	}
	var errs []error
	for _, sn := range gone {
		errs = append(errs, os.Remove(filepath.Join(dir, sn.ID)))
	}
	return errors.Join(errs...)
}

// Tail keeps the last lines of content, and no more than maxBytes, and only
// whole lines.
func Tail(content []byte, lines, maxBytes int) []byte {
	if len(content) > maxBytes {
		content = content[len(content)-maxBytes:]
		if i := bytes.IndexByte(content, '\n'); i >= 0 {
			content = content[i+1:]
		}
	}
	return lastLines(content, lines)
}

func lastLines(content []byte, n int) []byte {
	if n <= 0 {
		return content
	}
	end := len(content)
	if end > 0 && content[end-1] == '\n' {
		end--
	}
	for i := end - 1; i >= 0; i-- {
		if content[i] == '\n' {
			if n--; n == 0 {
				return content[i+1:]
			}
		}
	}
	return content
}

// Select keeps the lines that contain filter, ignoring case, then the last tail
// of them; zero for no limit.
func Select(content []byte, filter string, tail int) []byte {
	if filter == "" {
		return lastLines(content, tail)
	}
	want := strings.ToLower(filter)
	var out bytes.Buffer
	for line := range bytes.SplitSeq(content, []byte("\n")) {
		if len(line) > 0 && strings.Contains(strings.ToLower(string(line)), want) {
			out.Write(line)
			out.WriteByte('\n')
		}
	}
	return lastLines(out.Bytes(), tail)
}
