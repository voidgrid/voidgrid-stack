package stacks

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Hashes is what `docker compose config --hash` says: a hash of each service's
// configuration, which is the one compose put on the containers it made.
type Hashes struct {
	ByService map[string]string
	// Unset are variables the files use that nothing sets. Compose only warns,
	// and fills in blanks.
	Unset []string
}

// Compose prints the warning as a log line, with the quotes escaped in its message:
//
//	time=... level=warning msg="The \"X\" variable is not set. Defaulting to a blank string."
var unsetVariable = regexp.MustCompile(`The \\?"([^"\\]+)\\?" variable is not set`)

// ParseHashes reads the output of `docker compose config --hash "*"` and what it
// printed on stderr.
func ParseHashes(stdout, stderr string) Hashes {
	out := Hashes{ByService: map[string]string{}}
	sc := bufio.NewScanner(strings.NewReader(stdout))
	for sc.Scan() {
		if name, hash, ok := strings.Cut(strings.TrimSpace(sc.Text()), " "); ok && hash != "" {
			out.ByService[name] = strings.TrimSpace(hash)
		}
	}
	for _, m := range unsetVariable.FindAllStringSubmatch(stderr, -1) {
		if !slices.Contains(out.Unset, m[1]) {
			out.Unset = append(out.Unset, m[1])
		}
	}
	slices.Sort(out.Unset)
	return out
}

// Shape is what the files say about how services relate, apart from their
// configuration: which services they define, and which share another's network,
// pid or ipc namespace. Such a service is bound to the other's container, and
// must be recreated when that is.
type Shape struct {
	Names []string            // every service the files define, whatever its profiles
	Uses  map[string][]string // service -> the services whose namespaces it shares
}

// ParseShape reads `docker compose config --format json`. Only names are kept.
func ParseShape(raw []byte) (Shape, error) {
	var cfg struct {
		Services map[string]struct {
			NetworkMode string `json:"network_mode"`
			Pid         string `json:"pid"`
			Ipc         string `json:"ipc"`
		}
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Shape{}, fmt.Errorf("compose printed something unreadable: %w", err)
	}
	out := Shape{Uses: map[string][]string{}}
	for name, svc := range cfg.Services {
		out.Names = append(out.Names, name)
		for _, mode := range []string{svc.NetworkMode, svc.Pid, svc.Ipc} {
			if target, ok := strings.CutPrefix(mode, "service:"); ok && target != name && !slices.Contains(out.Uses[name], target) {
				out.Uses[name] = append(out.Uses[name], target)
			}
		}
		slices.Sort(out.Uses[name])
	}
	slices.Sort(out.Names)
	return out, nil
}

// Change is what applying does to a service.
type Change string

// The changes.
const (
	ChangeNone     Change = "unchanged"
	ChangeRecreate Change = "recreate" // a container made from other configuration is replaced
	ChangeCreate   Change = "create"   // no container yet, in a stack that has some
	ChangeRemove   Change = "remove"   // the files no longer define it, and it has containers
)

// ServicePlan is what applying does to one service.
type ServicePlan struct {
	Name   string
	Change Change
	// Drifted is set when a container was made from configuration other than
	// what the files say now, whatever is being edited.
	Drifted bool
	// Because names the services this one shares a namespace with, whose
	// recreation takes it along.
	Because []string
	// Foreign is the version of a Compose other than this host's that made the
	// container. Its hash cannot be compared, so only an edit that changes
	// the service's own configuration recreates it.
	Foreign string
	// Linked is set for a service that shares another's namespace. Compose makes
	// its container with the other's container ID, so the hash on the container
	// never matches the one the files give: it is recreated with the other, or
	// by an edit that changes it, and never by a difference in hash.
	Linked bool
}

// Plan is what an apply would do to a stack, from its files as they would be.
type Plan struct {
	Services []ServicePlan
	Unset    []string
	// ID names exactly this set of changes. An apply that finds another is
	// refused: the stack is not what was reviewed.
	ID string
}

func (p Plan) names(want func(Change) bool) []string {
	var out []string
	for _, s := range p.Services {
		if want(s.Change) {
			out = append(out, s.Name)
		}
	}
	return out
}

// Changed returns the names of the services the apply touches.
func (p Plan) Changed() []string { return p.names(func(c Change) bool { return c != ChangeNone }) }

// ToUp returns the services to bring to what the files say.
func (p Plan) ToUp() []string {
	return p.names(func(c Change) bool { return c == ChangeRecreate || c == ChangeCreate })
}

// ToRemove returns the services whose containers go.
func (p Plan) ToRemove() []string { return p.names(func(c Change) bool { return c == ChangeRemove }) }

// NeedsConfirmation reports whether the plan holds a surprise: a service
// recreated for a reason other than the edit, a container removed, or a
// variable that is not set.
func (p Plan) NeedsConfirmation() bool {
	return len(p.Unset) > 0 || slices.ContainsFunc(p.Services, func(s ServicePlan) bool {
		return s.Change == ChangeRemove || s.Drifted && s.Change != ChangeNone
	})
}

// MakePlan compares the hashes the files would give (next) with the containers
// of the stack, and with what the files give now (current, which may be empty
// when they cannot be read). A stack with no containers has nothing to apply:
// it is brought up by its own action. version is this host's Compose: a
// container made by another cannot be compared by hash.
func MakePlan(st Stack, current, next Hashes, shape Shape, version string) Plan {
	plan := Plan{Unset: next.Unset}
	anyContainer := slices.ContainsFunc(st.Service, func(s Service) bool { return len(s.Containers) > 0 })
	containersOf := map[string][]Container{}
	for _, svc := range st.Service {
		containersOf[svc.Name] = svc.Containers
	}
	names := make([]string, 0, len(next.ByService))
	for name := range next.ByService {
		names = append(names, name)
	}
	slices.Sort(names)

	byName := map[string]*ServicePlan{}
	for _, name := range names {
		sp := &ServicePlan{Name: name, Change: ChangeNone}
		containers := containersOf[name]
		switch {
		case !anyContainer:
		case len(containers) == 0:
			sp.Change = ChangeCreate
		default:
			for _, c := range containers {
				if c.ConfigHash == "" {
					continue // not made by a compose that records it: nothing to compare
				}
				now, known := current.ByService[name]
				foreign := c.ComposeVersion != "" && version != "" && c.ComposeVersion != version
				if foreign || len(shape.Uses[name]) > 0 {
					// The hash on the container cannot be compared with the
					// one the files give: the change this edit makes to the
					// service is all that can be told.
					sp.Linked = len(shape.Uses[name]) > 0
					if foreign {
						sp.Foreign = c.ComposeVersion
					}
					if known && now != next.ByService[name] {
						sp.Change = ChangeRecreate
					}
					continue
				}
				if c.ConfigHash != next.ByService[name] {
					sp.Change = ChangeRecreate
				}
				if known && c.ConfigHash != now {
					sp.Drifted = true
				}
			}
		}
		byName[name] = sp
	}

	// What shares a namespace with a service that is recreated goes with it.
	for moved := true; moved; {
		moved = false
		for _, name := range names {
			sp := byName[name]
			if sp.Change != ChangeNone || len(containersOf[name]) == 0 {
				continue
			}
			for _, dep := range shape.Uses[name] {
				if other, ok := byName[dep]; ok && (other.Change == ChangeRecreate || other.Change == ChangeCreate) {
					sp.Change = ChangeRecreate
					sp.Because = append(sp.Because, dep)
					moved = true
				}
			}
		}
	}

	var id strings.Builder
	for _, name := range names {
		sp := byName[name]
		if sp.Change != ChangeNone {
			fmt.Fprintf(&id, "%s=%s=%s\n", name, sp.Change, next.ByService[name])
		}
		plan.Services = append(plan.Services, *sp)
	}
	// What the files no longer define, and still has containers.
	if len(shape.Names) > 0 {
		var gone []string
		for _, svc := range st.Service {
			if len(svc.Containers) > 0 && !slices.Contains(shape.Names, svc.Name) {
				gone = append(gone, svc.Name)
			}
		}
		slices.Sort(gone)
		for _, name := range gone {
			fmt.Fprintf(&id, "%s=%s\n", name, ChangeRemove)
			plan.Services = append(plan.Services, ServicePlan{Name: name, Change: ChangeRemove})
		}
	}
	sum := sha256.Sum256([]byte(id.String()))
	plan.ID = hex.EncodeToString(sum[:16])
	return plan
}

// ApplyArgs are the compose arguments that bring the named services to what the
// files say and touch nothing else: no dependencies, no other service. A name
// that could pass for a flag is refused.
func ApplyArgs(up []string) ([]string, error) {
	if len(up) == 0 {
		return nil, fmt.Errorf("%w: nothing to apply", ErrInvalid)
	}
	for _, s := range up {
		if !name.MatchString(s) {
			return nil, fmt.Errorf("%w: invalid service name %q", ErrInvalid, s)
		}
	}
	return append([]string{"up", "-d", "--no-deps"}, up...), nil
}
