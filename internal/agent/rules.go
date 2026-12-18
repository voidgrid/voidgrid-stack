package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/rules"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

// logConfigs remembers how containers keep their logs. A container never
// changes that, so it is asked once, and forgotten with the container.
type logConfigs struct {
	mu   sync.Mutex
	byID map[string]docker.LogConfig
}

// forListing returns the configs of the listed containers, asking Docker for
// those it has not seen, and drops those of containers that are gone.
func (l *logConfigs) forListing(ctx context.Context, engine *docker.Client, ids []string) map[string]docker.LogConfig {
	l.mu.Lock()
	defer l.mu.Unlock()
	next := make(map[string]docker.LogConfig, len(ids))
	for _, id := range ids {
		if c, ok := l.byID[id]; ok {
			next[id] = c
		} else if c, err := engine.ContainerLogConfig(ctx, id); err == nil {
			next[id] = c
		}
	}
	l.byID = next
	return next
}

// protoRules turns the rules the server sent into rules to evaluate.
func protoRules(in []*agentpb.Rule) []rules.Rule {
	out := make([]rules.Rule, 0, len(in))
	for _, r := range in {
		// Title and the rest are for people; the agent needs only these.
		out = append(out, rules.Rule{ID: r.GetId(), Title: r.GetId(), Scope: rules.Scope(r.GetScope()), Check: r.GetCheck(), Message: r.GetMessage(), Enabled: true})
	}
	return out
}

// checkRules checks one stack, as compose resolved it, against the rules. A
// stack whose files cannot be read has no findings: nothing is known of it.
func checkRules(st stacks.Stack, rs []rules.Rule, logs map[string]docker.LogConfig) rules.Result {
	var config map[string]any
	if raw := st.Config(); len(raw) == 0 || json.Unmarshal(raw, &config) != nil || st.Error != "" {
		return rules.Result{}
	}
	in := rules.Input{Config: config}
	for _, f := range stacks.ComposeFiles(st) {
		in.Files = append(in.Files, filepath.Base(f))
	}
	for _, svc := range st.Service {
		for _, c := range svc.Containers {
			if cfg, ok := logs[c.ID]; ok && !svc.Orphan {
				in.Containers = append(in.Containers, rules.Container{Name: c.Name, Service: svc.Name, LogDriver: cfg.Driver, LogOptions: cfg.Options})
			}
		}
	}
	return rules.Evaluate(rs, in)
}
