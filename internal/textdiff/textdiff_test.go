package textdiff

import (
	"strings"
	"testing"
)

func TestUnified(t *testing.T) {
	a := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\n"
	b := "a\nb\nc\nd\nE\nf\ng\nh\ni\nj\nk\nl\nm\n"
	want := `--- old
+++ new
@@ -2,7 +2,7 @@
 b
 c
 d
-e
+E
 f
 g
 h
@@ -10,3 +10,4 @@
 j
 k
 l
+m
`
	if got := Unified("old", "new", a, b); got != want {
		t.Errorf("diff =\n%s\nwant\n%s", got, want)
	}
}

func TestNoDifferenceNoDiff(t *testing.T) {
	if got := Unified("a", "b", "x\ny\n", "x\ny\n"); got != "" {
		t.Errorf("diff = %q", got)
	}
}

func TestAMissingFinalNewlineIsAChange(t *testing.T) {
	got := Unified("a", "b", "x\ny", "x\ny\n")
	if !strings.Contains(got, "-y\n\\ No newline at end of file\n+y\n") {
		t.Errorf("diff = %q", got)
	}
}

func TestFromAndToEmpty(t *testing.T) {
	if got := Unified("a", "b", "", "x\n"); !strings.Contains(got, "@@ -1,0 +1,1 @@\n+x\n") {
		t.Errorf("from empty = %q", got)
	}
	if got := Unified("a", "b", "x\n", ""); !strings.Contains(got, "@@ -1,1 +1,0 @@\n-x\n") {
		t.Errorf("to empty = %q", got)
	}
}

func TestTooLongToCompareSaysSo(t *testing.T) {
	a := strings.Repeat("a\n", 3000) + "mid\n" + strings.Repeat("a\n", 0)
	var sb strings.Builder
	for i := range 3000 {
		sb.WriteString("b")
		sb.WriteString(strings.Repeat("x", i%7))
		sb.WriteString("\n")
	}
	got := Unified("a", "b", a, sb.String())
	if !strings.Contains(got, "too long to compare") || strings.Contains(got, "@@") {
		t.Errorf("diff = %.200q", got)
	}
}
