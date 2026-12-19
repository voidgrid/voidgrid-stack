// Package stacks finds the compose projects on a host. The files in the stack
// directories say what exists; Docker says what state it is in.
package stacks

import (
	"slices"
	"strings"
	"time"
)

// Stack is one compose project.
type Stack struct {
	Project string    `json:"project"`
	Dir     string    `json:"dir"`
	Files   []string  `json:"files,omitempty"` // as its containers record them; empty when down
	Error   string    `json:"error,omitempty"` // why the files could not be parsed
	Service []Service `json:"services"`
	// Profiles are the compose profiles chosen for it on the server.
	Profiles []string `json:"profiles,omitempty"`

	// Findings are the places the stack breaks a rule, and Waived those it
	// breaks with a waiver. The server fills them in.
	Findings []Finding `json:"findings,omitempty"`
	Waived   []Waived  `json:"waived,omitempty"`
	// Ingress marks the stack that carries the others' traffic: in a batch of
	// updates it goes last.
	Ingress bool `json:"ingress,omitempty"`
	// UpdatesAvailable is how many services had a newer image or tag when the
	// stack was last checked, which is done now and then and after changes.
	UpdatesAvailable int `json:"updates_available,omitempty"`

	query  Query  // how to run compose for it
	config []byte // what compose printed, resolved: stays on the host
}

// Config is the stack as compose resolved it, with its environment values. It is
// for checking rules on the host, and never leaves it.
func (s Stack) Config() []byte { return s.config }

// Finding is a place a rule is not met.
type Finding struct {
	Rule    string `json:"rule"`
	Title   string `json:"title,omitempty"`
	Subject string `json:"subject,omitempty" doc:"the service, empty for the stack"`
	Message string `json:"message"`
}

// Waived is a finding someone has said is on purpose.
type Waived struct {
	Finding
	WaiverID  string     `json:"waiver_id"`
	Reason    string     `json:"reason"`
	Actor     string     `json:"actor"`
	WaivedAt  time.Time  `json:"waived_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Query is how to run compose for the stack: what the agent found, not what a
// caller says.
func (s Stack) Query() Query { return s.query }

// Service is a service in the files, or one only its containers know of.
type Service struct {
	Name       string      `json:"name"`
	Image      string      `json:"image,omitempty"`
	Profiles   []string    `json:"profiles,omitempty"`
	Orphan     bool        `json:"orphan,omitempty"` // running, but no longer in the files
	Containers []Container `json:"containers"`
}

// Container is one container of a service.
type Container struct {
	ID       string `json:"-"` // stays on the host
	Name     string `json:"name"`
	Image    string `json:"image"`
	ImageID  string `json:"-"`                // what the container was made from; stays on the host
	State    string `json:"state"`            // Docker's: running, exited, restarting, ...
	Health   string `json:"health,omitempty"` // healthy, unhealthy or starting
	ExitCode int    `json:"exit_code,omitempty"`
	Status   string `json:"status"`         // Docker's text, with the age
	Idle     bool   `json:"idle,omitempty"` // stopped by Sablier, to be started on demand
	// ConfigHash is what compose recorded of the service's configuration when it
	// made the container. It stays on the host.
	ConfigHash string `json:"-"`
	// ComposeVersion is the version of Compose that made the container.
	ComposeVersion string `json:"-"`
}

// Condition is what to show for the container.
func (c Container) Condition() string {
	switch {
	case c.Idle:
		return "idle"
	case c.State == "running" && c.Health != "" && c.Health != "healthy":
		return c.Health
	default:
		return c.State
	}
}

// Stack states.
const (
	StateRunning = "running"
	StatePartial = "partial" // something that should run does not
	StateIdle    = "idle"    // nothing runs, all of it waiting on Sablier
	StateStopped = "stopped" // has containers, none running
	StateDown    = "down"    // no containers
)

// State sums up the containers of a stack.
func (s Stack) State() string {
	var total, running, idle, failed, missing int
	for _, svc := range s.Service {
		if len(svc.Containers) == 0 && len(svc.Profiles) == 0 {
			missing++
		}
		for _, c := range svc.Containers {
			total++
			switch {
			case c.State == "running" && c.Health != "unhealthy":
				running++
			case c.Idle:
				idle++
			case c.State == "exited" && c.ExitCode == 0:
				// A job that finished, unless nothing else runs either.
			default:
				failed++
			}
		}
	}
	switch {
	case total == 0:
		return StateDown
	case running > 0 && failed == 0 && missing == 0:
		return StateRunning
	case running > 0:
		return StatePartial
	case idle > 0 && failed == 0:
		return StateIdle
	default:
		return StateStopped
	}
}

// Running counts running containers and all of them.
func (s Stack) Running() (running, total int) {
	for _, svc := range s.Service {
		for _, c := range svc.Containers {
			total++
			if c.State == "running" {
				running++
			}
		}
	}
	return running, total
}

// Matches reports whether the search text is in the stack's name or directory,
// or in a service, container or image name. Empty text matches everything.
func (s Stack) Matches(q string) bool {
	if has(q, s.Project, s.Dir) {
		return true
	}
	return slices.ContainsFunc(s.Service, func(svc Service) bool {
		return has(q, svc.Name, svc.Image) || slices.ContainsFunc(svc.Containers, func(c Container) bool {
			return has(q, c.Name, c.Image)
		})
	})
}

// has reports whether q is in any of the fields, ignoring case.
func has(q string, fields ...string) bool {
	q = strings.ToLower(strings.TrimSpace(q))
	return slices.ContainsFunc(fields, func(f string) bool { return strings.Contains(strings.ToLower(f), q) })
}

// MatchesContainer is the same for one container of this stack.
func (s Stack) MatchesContainer(q string, svc Service, c Container) bool {
	return has(q, s.Project, svc.Name, c.Name, c.Image, c.Condition(), c.Health)
}
