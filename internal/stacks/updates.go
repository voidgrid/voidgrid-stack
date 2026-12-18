package stacks

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// Update statuses.
const (
	UpdateCurrent = "current" // the registry's image is the one on the host, and runs
	UpdateDigest  = "digest"  // the registry has another image for the tag
	UpdatePulled  = "pulled"  // the host has a newer image than the container runs
	UpdateSkipped = "skipped" // not checked, and Why says why
	UpdateUnknown = "unknown" // the registry could not be asked, and Why says why
)

// UpdateID names what an update would do, so that one that runs is the one that
// was reviewed: the service, its image, what the registry and the host have,
// the newer tag, and whether the tag is taken.
func UpdateID(service, image, status, remote, local, newTag string, useTag bool) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{service, image, status, remote, local, newTag, boolText(useTag)}, "\x00")))
	return hex.EncodeToString(sum[:])
}

func boolText(b bool) string {
	if b {
		return "tag"
	}
	return "digest"
}

// Dependents lists the services that share the namespace of the service, or of
// one that does: recreating it leaves them without a network unless they are
// recreated with it.
func Dependents(shape Shape, service string) []string {
	in := map[string]bool{service: true}
	for changed := true; changed; {
		changed = false
		for name, uses := range shape.Uses {
			if !in[name] && slices.ContainsFunc(uses, func(u string) bool { return in[u] }) {
				in[name], changed = true, true
			}
		}
	}
	delete(in, service)
	out := make([]string, 0, len(in))
	for name := range in {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// EditImage changes the image of every line `image: old` in a compose file to
// new, leaving the rest of the text as it is, and returns the new text and how
// many lines it changed.
func EditImage(content, old, replacement string) (string, int) {
	lines := strings.SplitAfter(content, "\n")
	n := 0
	for i, line := range lines {
		rest, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), "image:")
		if !ok {
			continue
		}
		value, _, _ := strings.Cut(rest, " #")
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		if value != old {
			continue
		}
		at := strings.Index(line, "image:") + len("image:")
		j := strings.Index(line[at:], old)
		lines[i] = line[:at+j] + replacement + line[at+j+len(old):]
		n++
	}
	return strings.Join(lines, ""), n
}
