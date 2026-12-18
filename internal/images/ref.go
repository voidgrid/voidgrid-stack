// Package images reads image references and asks registries about them.
package images

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Ref is an image reference, as docker reads it.
type Ref struct {
	// Registry is the host as written, or docker.io when the name has none.
	Registry string
	// Repo is the repository on that registry, with library/ added for the
	// official images of Docker Hub.
	Repo string
	// Tag is the tag, latest when the reference has none and no digest.
	Tag string
	// Digest is set when the reference is pinned by digest.
	Digest string
}

// ErrRef is a reference that cannot be read.
var ErrRef = errors.New("not an image reference")

var (
	repoPart = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)
	tagName  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	digestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// Parse reads an image reference such as nginx:1.27, ghcr.io/o/r:v1 or
// registry:5000/r@sha256:....
func Parse(s string) (Ref, error) {
	var r Ref
	rest := s
	if before, digest, ok := strings.Cut(rest, "@"); ok {
		rest, r.Digest = before, digest
		if !digestRe.MatchString(digest) {
			return Ref{}, fmt.Errorf("%w: %q has an invalid digest", ErrRef, s)
		}
	}
	r.Registry = "docker.io"
	if first, after, ok := strings.Cut(rest, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Registry, rest = first, after
	}
	last := rest
	if i := strings.LastIndex(rest, "/"); i >= 0 {
		last = rest[i+1:]
	}
	if i := strings.LastIndex(last, ":"); i >= 0 {
		r.Tag = last[i+1:]
		rest = rest[:len(rest)-len(last)+i]
		if !tagName.MatchString(r.Tag) {
			return Ref{}, fmt.Errorf("%w: %q has an invalid tag", ErrRef, s)
		}
	}
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	if r.Registry == "index.docker.io" {
		r.Registry = "docker.io"
	}
	if r.Registry == "docker.io" && !strings.Contains(rest, "/") {
		rest = "library/" + rest
	}
	for part := range strings.SplitSeq(rest, "/") {
		if !repoPart.MatchString(part) {
			return Ref{}, fmt.Errorf("%w: %q has an invalid repository", ErrRef, s)
		}
	}
	r.Repo = rest
	return r, nil
}

// Host is where to ask the registry.
func (r Ref) Host() string {
	if r.Registry == "docker.io" {
		return "registry-1.docker.io"
	}
	return r.Registry
}

// WithTag is the reference as written, s, with its tag replaced.
func WithTag(s, tag string) (string, error) {
	if strings.Contains(s, "@") {
		return "", fmt.Errorf("%w: %q is pinned by digest", ErrRef, s)
	}
	i := strings.LastIndex(s, "/")
	j := strings.LastIndex(s, ":")
	if j < 0 || j < i {
		return "", fmt.Errorf("%w: %q has no tag", ErrRef, s)
	}
	return s[:j+1] + tag, nil
}

// Version is a tag that reads as a version: 1.27, v2.3.1, 16-alpine.
type Version struct {
	Prefix string
	Parts  []int
	Suffix string
}

var versionTag = regexp.MustCompile(`^(v?)(\d+(?:\.\d+)*)((?:[-_].*)?)$`)

// ParseVersion reads a tag as a version, if it is one.
func ParseVersion(tag string) (Version, bool) {
	m := versionTag.FindStringSubmatch(tag)
	if m == nil {
		return Version{}, false
	}
	v := Version{Prefix: m[1], Suffix: m[3]}
	for p := range strings.SplitSeq(m[2], ".") {
		n, err := strconv.Atoi(p)
		if err != nil || len(p) > 9 {
			return Version{}, false
		}
		v.Parts = append(v.Parts, n)
	}
	return v, true
}

// same reports whether o is written in the same way as v: the same prefix and
// suffix, the same number of parts.
func (v Version) same(o Version) bool {
	return v.Prefix == o.Prefix && v.Suffix == o.Suffix && len(v.Parts) == len(o.Parts)
}

func (v Version) less(o Version) bool {
	for i := range v.Parts {
		if v.Parts[i] != o.Parts[i] {
			return v.Parts[i] < o.Parts[i]
		}
	}
	return false
}

// NewerTag picks the newest of tags that is a later version of the same shape
// as current: same prefix and suffix, so 16-alpine is not offered 17 or
// 17-slim, and as many parts. Pre-releases have another suffix and never match.
// major is set when the first part of the version changes.
func NewerTag(current string, tags []string) (tag string, major bool) {
	cv, ok := ParseVersion(current)
	if !ok {
		return "", false
	}
	best := cv
	for _, t := range tags {
		if v, ok := ParseVersion(t); ok && cv.same(v) && best.less(v) {
			best, tag = v, t
		}
	}
	return tag, tag != "" && best.Parts[0] != cv.Parts[0]
}
