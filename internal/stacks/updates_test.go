package stacks

import (
	"slices"
	"testing"
)

func TestEditImageChangesOnlyTheImageLine(t *testing.T) {
	in := "services:\n  a:\n    image: nginx:1.27 # web\n    environment:\n      - image: nginx:1.27x\n  b:\n    image: \"nginx:1.27\"\n  c:\n    image: nginx:1.270\n"
	got, n := EditImage(in, "nginx:1.27", "nginx:1.28")
	want := "services:\n  a:\n    image: nginx:1.28 # web\n    environment:\n      - image: nginx:1.27x\n  b:\n    image: \"nginx:1.28\"\n  c:\n    image: nginx:1.270\n"
	if n != 2 || got != want {
		t.Errorf("n = %d, got:\n%s", n, got)
	}
	if got, n := EditImage("image: other:1\n", "nginx:1.27", "x"); n != 0 || got != "image: other:1\n" {
		t.Errorf("no match: %d %q", n, got)
	}
	if got, n := EditImage("image: nginx:1.27", "nginx:1.27", "nginx:2"); n != 1 || got != "image: nginx:2" {
		t.Errorf("no newline: %d %q", n, got)
	}
}

func TestDependentsFollowChains(t *testing.T) {
	shape := Shape{Uses: map[string][]string{"vpn-app": {"vpn"}, "tool": {"vpn-app"}, "other": {"db"}}}
	if got := Dependents(shape, "vpn"); !slices.Equal(got, []string{"tool", "vpn-app"}) {
		t.Errorf("got %v", got)
	}
	if got := Dependents(shape, "web"); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}

func TestUpdateIDChangesWithAnything(t *testing.T) {
	base := UpdateID("web", "nginx:1", UpdateDigest, "r", "l", "", false)
	for _, other := range []string{
		UpdateID("web2", "nginx:1", UpdateDigest, "r", "l", "", false),
		UpdateID("web", "nginx:2", UpdateDigest, "r", "l", "", false),
		UpdateID("web", "nginx:1", UpdatePulled, "r", "l", "", false),
		UpdateID("web", "nginx:1", UpdateDigest, "r2", "l", "", false),
		UpdateID("web", "nginx:1", UpdateDigest, "r", "l2", "", false),
		UpdateID("web", "nginx:1", UpdateDigest, "r", "l", "1.1", false),
		UpdateID("web", "nginx:1", UpdateDigest, "r", "l", "", true),
	} {
		if other == base {
			t.Error("a change did not change the ID")
		}
	}
}
