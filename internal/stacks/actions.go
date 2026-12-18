package stacks

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// Action is something to do to a stack, or to one of its services.
type Action string

// The actions. All of them go through docker compose on the stack's own files.
const (
	ActionUp       Action = "up"       // create what is missing, recreate what changed
	ActionDown     Action = "down"     // remove the containers and networks, keep the volumes
	ActionStop     Action = "stop"     // stop, keeping the containers
	ActionStart    Action = "start"    // start stopped containers, changing nothing else
	ActionRestart  Action = "restart"  // restart the containers
	ActionPull     Action = "pull"     // pull the images
	ActionRedeploy Action = "redeploy" // recreate every container
)

// Actions lists them all.
var Actions = []Action{ActionUp, ActionDown, ActionStop, ActionStart, ActionRestart, ActionPull, ActionRedeploy}

// ErrInvalid is a request that no stack could do.
var ErrInvalid = errors.New("invalid request")

var name = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// ValidProfile reports whether s can be a compose profile name.
func ValidProfile(s string) bool { return len(s) <= 64 && name.MatchString(s) }

// Args returns the compose arguments for the action. The service, if any, must
// be one the stack's files define: nothing a caller sends is passed on as it
// came.
func Args(a Action, service string, st Stack) ([]string, error) {
	var args []string
	switch a {
	case ActionUp:
		args = []string{"up", "-d"}
	case ActionDown:
		args = []string{"down"}
	case ActionStop, ActionStart, ActionRestart, ActionPull:
		args = []string{string(a)}
	case ActionRedeploy:
		args = []string{"up", "-d", "--force-recreate"}
	default:
		return nil, fmt.Errorf("%w: unknown action %q", ErrInvalid, a)
	}
	if service == "" {
		return args, nil
	}
	if a == ActionUp || a == ActionDown || a == ActionRedeploy {
		return nil, fmt.Errorf("%w: %s applies to the whole stack", ErrInvalid, a)
	}
	known := slices.ContainsFunc(st.Service, func(s Service) bool { return s.Name == service && !s.Orphan })
	if !known || !name.MatchString(service) {
		return nil, fmt.Errorf("%w: the stack's files have no service %q", ErrInvalid, service)
	}
	return append(args, service), nil
}
