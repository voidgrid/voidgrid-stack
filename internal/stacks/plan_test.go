package stacks

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestParseHashes(t *testing.T) {
	h := ParseHashes("app abc123\ndb def456\n\nbad\n", "time=x level=warning msg=\"The \\\"B\\\" variable is not set. Defaulting to a blank string.\"\nThe \"A\" variable is not set. Defaulting.\nThe \"B\" variable is not set again\n")
	if h.ByService["app"] != "abc123" || h.ByService["db"] != "def456" || len(h.ByService) != 2 {
		t.Errorf("hashes = %v", h.ByService)
	}
	if !slices.Equal(h.Unset, []string{"A", "B"}) {
		t.Errorf("unset = %v", h.Unset)
	}
}

func stackWith(hashes map[string]string) Stack {
	var st Stack
	for name, hash := range hashes {
		svc := Service{Name: name}
		if hash != "-" {
			svc.Containers = []Container{{Name: name + "-1", State: "running", ConfigHash: hash}}
		}
		st.Service = append(st.Service, svc)
	}
	return st
}

func TestMakePlan(t *testing.T) {
	st := stackWith(map[string]string{"app": "h1", "db": "h2", "new": "-", "plain": "", "other": "h3"})
	current := Hashes{ByService: map[string]string{"app": "h1", "db": "h2", "plain": "h4", "other": "x"}}
	next := Hashes{ByService: map[string]string{"app": "h1b", "db": "h2", "new": "h5", "plain": "h4", "other": "h3"}}
	plan := MakePlan(st, current, next, Shape{}, "5.8.1")
	got := map[string]ServicePlan{}
	for _, s := range plan.Services {
		got[s.Name] = s
	}
	for name, want := range map[string]ServicePlan{
		"app":   {Name: "app", Change: ChangeRecreate},
		"db":    {Name: "db", Change: ChangeNone},
		"new":   {Name: "new", Change: ChangeCreate},
		"plain": {Name: "plain", Change: ChangeNone}, // no hash on its container: nothing to compare
		"other": {Name: "other", Change: ChangeNone, Drifted: true},
	} {
		if !reflect.DeepEqual(got[name], want) {
			t.Errorf("%s = %+v, want %+v", name, got[name], want)
		}
	}
	if !slices.Equal(plan.Changed(), []string{"app", "new"}) {
		t.Errorf("changed = %v", plan.Changed())
	}
	if plan.NeedsConfirmation() {
		t.Error("a drifted service that nothing recreates asked for confirmation")
	}
	same := MakePlan(st, current, next, Shape{}, "5.8.1")
	if same.ID != plan.ID || plan.ID == "" {
		t.Errorf("ids = %q, %q", plan.ID, same.ID)
	}
	next.ByService["app"] = "h1c"
	if MakePlan(st, current, next, Shape{}, "5.8.1").ID == plan.ID {
		t.Error("another hash gave the same plan")
	}
}

func TestPlanWarnings(t *testing.T) {
	st := stackWith(map[string]string{"app": "h1"})
	drifted := MakePlan(st, Hashes{ByService: map[string]string{"app": "h0"}}, Hashes{ByService: map[string]string{"app": "h0"}}, Shape{}, "")
	if !drifted.NeedsConfirmation() || !drifted.Services[0].Drifted {
		t.Errorf("drift = %+v", drifted)
	}
	unset := MakePlan(st, Hashes{}, Hashes{ByService: map[string]string{"app": "h1"}, Unset: []string{"X"}}, Shape{}, "")
	if !unset.NeedsConfirmation() {
		t.Error("an unset variable asked for no confirmation")
	}
	if got := MakePlan(st, Hashes{}, Hashes{ByService: map[string]string{"app": "h9"}}, Shape{}, ""); got.NeedsConfirmation() {
		t.Errorf("a plain edit asked for confirmation: %+v", got)
	}
}

func TestADownStackHasNothingToApply(t *testing.T) {
	st := stackWith(map[string]string{"app": "-", "db": "-"})
	plan := MakePlan(st, Hashes{}, Hashes{ByService: map[string]string{"app": "h", "db": "h"}}, Shape{}, "")
	if len(plan.Changed()) != 0 {
		t.Errorf("changed = %v", plan.Changed())
	}
}

func TestApplyArgs(t *testing.T) {
	args, err := ApplyArgs([]string{"app", "db"})
	if got := strings.Join(args, " "); err != nil || got != "up -d --no-deps app db" {
		t.Errorf("args = %q, %v", got, err)
	}
	for _, bad := range [][]string{nil, {"--all"}, {"app", "-x"}, {""}} {
		if _, err := ApplyArgs(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q = %v", bad, err)
		}
	}
}

// A service that shares another's network is bound to that container: when the
// other is recreated, it must be too, or it keeps a namespace that is gone.
func TestWhatSharesANamespaceIsRecreatedWithIt(t *testing.T) {
	st := stackWith(map[string]string{"vpn": "h1", "app": "h2", "other": "h3", "idle": "-"})
	shape := Shape{
		Names: []string{"vpn", "app", "other", "idle", "chain"},
		Uses:  map[string][]string{"app": {"vpn"}, "chain": {"app"}, "idle": {"vpn"}},
	}
	st.Service = append(st.Service, Service{Name: "chain", Containers: []Container{{State: "running", ConfigHash: "h4"}}})
	current := Hashes{ByService: map[string]string{"vpn": "h1", "app": "h2", "other": "h3", "idle": "h5", "chain": "h4"}}
	next := Hashes{ByService: map[string]string{"vpn": "h1b", "app": "h2", "other": "h3", "idle": "h5", "chain": "h4"}}
	plan := MakePlan(st, current, next, shape, "5.8.1")
	got := map[string]ServicePlan{}
	for _, sp := range plan.Services {
		got[sp.Name] = sp
	}
	if got["vpn"].Change != ChangeRecreate || len(got["vpn"].Because) != 0 {
		t.Errorf("vpn = %+v", got["vpn"])
	}
	if got["app"].Change != ChangeRecreate || !slices.Equal(got["app"].Because, []string{"vpn"}) {
		t.Errorf("app = %+v", got["app"])
	}
	if got["chain"].Change != ChangeRecreate || !slices.Equal(got["chain"].Because, []string{"app"}) {
		t.Errorf("a service that shares what is carried along = %+v", got["chain"])
	}
	if got["other"].Change != ChangeNone {
		t.Errorf("other = %+v", got["other"])
	}
	if got["idle"].Change != ChangeCreate {
		t.Errorf("a service with no container is created: %+v", got["idle"])
	}
	if !slices.Equal(plan.ToUp(), []string{"app", "chain", "idle", "vpn"}) {
		t.Errorf("to bring up = %v", plan.ToUp())
	}
	if plan.NeedsConfirmation() {
		t.Error("a dependent asked for confirmation")
	}
	alone := MakePlan(st, current, current, shape, "5.8.1")
	if len(alone.Changed()) != 1 { // idle has no container, in a stack that has some
		t.Errorf("nothing changed, yet %v", alone.Changed())
	}
}

// Compose hashes a service that shares another's namespace with the other's
// container ID, so the hash on its container never matches `config --hash`.
func TestALinkedServiceIsNeverDriftFromItsHash(t *testing.T) {
	st := stackWith(map[string]string{"vpn": "h1", "app": "made-with-the-container-id"})
	shape := Shape{Names: []string{"vpn", "app"}, Uses: map[string][]string{"app": {"vpn"}}}
	hashes := Hashes{ByService: map[string]string{"vpn": "h1", "app": "from-the-files"}}
	plan := MakePlan(st, hashes, hashes, shape, "5.8.1")
	linked := false
	for _, sp := range plan.Services {
		if sp.Change != ChangeNone || sp.Drifted {
			t.Errorf("%+v", sp)
		}
		linked = linked || sp.Linked
	}
	if !linked {
		t.Error("the linked service is not marked")
	}
	edited := Hashes{ByService: map[string]string{"vpn": "h1", "app": "after-an-edit"}}
	for _, sp := range MakePlan(st, hashes, edited, shape, "5.8.1").Services {
		if sp.Name == "app" && sp.Change != ChangeRecreate {
			t.Errorf("an edit to a linked service = %+v", sp)
		}
	}
}

func TestWhatTheFilesNoLongerDefineIsRemovedOnConfirmation(t *testing.T) {
	st := stackWith(map[string]string{"app": "h1", "old": "h2", "gone": "-"})
	shape := Shape{Names: []string{"app"}}
	next := Hashes{ByService: map[string]string{"app": "h1"}}
	plan := MakePlan(st, next, next, shape, "5.8.1")
	if !slices.Equal(plan.ToRemove(), []string{"old"}) || len(plan.ToUp()) != 0 {
		t.Errorf("remove %v, up %v", plan.ToRemove(), plan.ToUp())
	}
	if !plan.NeedsConfirmation() {
		t.Error("a removal asked for no confirmation")
	}
	if kept := MakePlan(st, next, next, Shape{}, "5.8.1"); len(kept.ToRemove()) != 0 {
		t.Errorf("with no shape, %v would be removed", kept.ToRemove())
	}
	other := MakePlan(st, next, next, Shape{Names: []string{"app", "old"}}, "5.8.1")
	if other.ID == plan.ID || len(other.ToRemove()) != 0 {
		t.Error("the plan did not change with what is removed")
	}
}

func TestAContainerFromAnotherComposeIsOnlyRecreatedByAnEdit(t *testing.T) {
	st := stackWith(map[string]string{"app": "old-algorithm-hash"})
	st.Service[0].Containers[0].ComposeVersion = "2.20.0"
	same := Hashes{ByService: map[string]string{"app": "hash-now"}}
	plan := MakePlan(st, same, same, Shape{}, "5.8.1")
	if sp := plan.Services[0]; sp.Change != ChangeNone || sp.Drifted || sp.Foreign != "2.20.0" {
		t.Errorf("no edit = %+v", sp)
	}
	edited := Hashes{ByService: map[string]string{"app": "hash-after-edit"}}
	if sp := MakePlan(st, same, edited, Shape{}, "5.8.1").Services[0]; sp.Change != ChangeRecreate || sp.Foreign == "" {
		t.Errorf("an edit = %+v", sp)
	}
	if sp := MakePlan(st, same, same, Shape{}, "2.20.0").Services[0]; sp.Change != ChangeRecreate || sp.Foreign != "" {
		t.Errorf("the same version compares by hash: %+v", sp)
	}
}

func TestParseShape(t *testing.T) {
	shape, err := ParseShape([]byte(`{"services":{
		"vpn":{"image":"x"},
		"app":{"network_mode":"service:vpn"},
		"host":{"network_mode":"host"},
		"p":{"pid":"service:app","ipc":"service:vpn","network_mode":"service:vpn"},
		"self":{"network_mode":"service:self"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(shape.Names, []string{"app", "host", "p", "self", "vpn"}) {
		t.Errorf("names = %v", shape.Names)
	}
	if !slices.Equal(shape.Uses["app"], []string{"vpn"}) || !slices.Equal(shape.Uses["p"], []string{"app", "vpn"}) || len(shape.Uses["host"]) != 0 || len(shape.Uses["self"]) != 0 {
		t.Errorf("uses = %v", shape.Uses)
	}
	if _, err := ParseShape([]byte("nonsense")); err == nil {
		t.Error("nonsense parsed")
	}
}

func TestFilesOf(t *testing.T) {
	root := t.TempDir()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("docker-compose.yml")
	write("docker-compose.override.yaml")
	write(".env")
	write("compose.override.yaml") // not the override of docker-compose.yml
	var names []string
	for _, f := range FilesOf(Stack{Dir: root}) {
		if !f.Editable {
			t.Errorf("%s is not editable", f.Name)
		}
		names = append(names, string(f.Kind)+":"+f.Name)
	}
	want := []string{"compose:docker-compose.yml", "compose:docker-compose.override.yaml", "env:.env"}
	if !slices.Equal(names, want) {
		t.Errorf("files = %v, want %v", names, want)
	}
	if _, ok := FileNamed(Stack{Dir: root}, "../x"); ok {
		t.Error("a name outside the directory was found")
	}
	if _, ok := FileNamed(Stack{Dir: root}, "compose.override.yaml"); ok {
		t.Error("a file the stack does not use was found")
	}
}
