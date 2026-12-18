// Package textdiff shows what changed between two texts, line by line, in the
// unified format.
package textdiff

import (
	"fmt"
	"strings"
)

// maxCells bounds the work of comparing two texts: lines of one times lines of
// the other, after the shared start and end are dropped.
const maxCells = 4_000_000

// context is how many unchanged lines are shown around a change.
const context = 3

type op struct {
	kind byte // ' ', '-' or '+'
	text string
}

// Unified returns the difference between a and b, or "" if there is none.
// Texts too different and too long to compare cheaply come back as a note that
// says so, never as a wrong diff.
func Unified(oldName, newName, a, b string) string {
	if a == b {
		return ""
	}
	x, y := lines(a), lines(b)
	ops, ok := diff(x, y)
	if !ok {
		return fmt.Sprintf("--- %s\n+++ %s\n(the files differ, but are too long to compare line by line)\n", oldName, newName)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", oldName, newName)
	hunks(&sb, ops)
	return sb.String()
}

// lines splits keeping a marker for a missing final newline, so that adding or
// removing it shows as a change.
func lines(s string) []string {
	if s == "" {
		return nil
	}
	out := strings.Split(s, "\n")
	if out[len(out)-1] == "" {
		return out[:len(out)-1]
	}
	out[len(out)-1] += "\x00" // no newline at the end of the file
	return out
}

func diff(x, y []string) ([]op, bool) {
	start := 0
	for start < len(x) && start < len(y) && x[start] == y[start] {
		start++
	}
	endX, endY := len(x), len(y)
	for endX > start && endY > start && x[endX-1] == y[endY-1] {
		endX--
		endY--
	}
	mid, mx, my := []op(nil), x[start:endX], y[start:endY]
	if len(mx)*len(my) > maxCells {
		return nil, false
	}
	// lcs[i][j] is the length of the longest common run of mx[i:] and my[j:].
	lcs := make([][]int32, len(mx)+1)
	for i := range lcs {
		lcs[i] = make([]int32, len(my)+1)
	}
	for i := len(mx) - 1; i >= 0; i-- {
		for j := len(my) - 1; j >= 0; j-- {
			if mx[i] == my[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	for i, j := 0, 0; i < len(mx) || j < len(my); {
		switch {
		case i < len(mx) && j < len(my) && mx[i] == my[j]:
			mid = append(mid, op{' ', mx[i]})
			i++
			j++
		case i < len(mx) && (j == len(my) || lcs[i+1][j] >= lcs[i][j+1]):
			mid = append(mid, op{'-', mx[i]}) // a removal comes before what replaces it
			i++
		default:
			mid = append(mid, op{'+', my[j]})
			j++
		}
	}
	out := make([]op, 0, start+len(mid)+len(x)-endX)
	for _, l := range x[:start] {
		out = append(out, op{' ', l})
	}
	out = append(out, mid...)
	for _, l := range x[endX:] {
		out = append(out, op{' ', l})
	}
	return out, true
}

// hunks writes the changes with a few lines of context, merging those close
// together.
func hunks(sb *strings.Builder, ops []op) {
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		from := max(0, i-context)
		end := i
		for j := i; j < len(ops); j++ {
			if ops[j].kind != ' ' {
				end = j
			} else if j-end > 2*context {
				break
			}
		}
		to := min(len(ops), end+1+context)
		oldStart, newStart, oldN, newN := 1, 1, 0, 0
		for _, o := range ops[:from] {
			if o.kind != '+' {
				oldStart++
			}
			if o.kind != '-' {
				newStart++
			}
		}
		for _, o := range ops[from:to] {
			if o.kind != '+' {
				oldN++
			}
			if o.kind != '-' {
				newN++
			}
		}
		fmt.Fprintf(sb, "@@ -%d,%d +%d,%d @@\n", oldStart, oldN, newStart, newN)
		for _, o := range ops[from:to] {
			text := o.text
			if t, ok := strings.CutSuffix(text, "\x00"); ok {
				text = t + "\n\\ No newline at end of file"
			}
			fmt.Fprintf(sb, "%c%s\n", o.kind, text)
		}
		i = to
	}
}
