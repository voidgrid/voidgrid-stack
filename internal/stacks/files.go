package stacks

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// FileKind is what a file of a stack is for.
type FileKind string

// The kinds of file a stack is edited through.
const (
	KindCompose FileKind = "compose"
	KindEnv     FileKind = "env"
)

// File is a file the stack's configuration comes from.
type File struct {
	Name string   // relative to the stack's directory; the way to ask for it
	Kind FileKind // compose or env
	// Path is the file as compose is told of it; Real is where it is, after
	// symlinks. A write goes to Real.
	Path, Real string
	// Editable is false for a file outside the stack's directory: the agent
	// writes only where the stack lives.
	Editable bool
}

var overrideFiles = map[string][]string{
	"compose.yaml":        {"compose.override.yaml", "compose.override.yml"},
	"compose.yml":         {"compose.override.yaml", "compose.override.yml"},
	"docker-compose.yaml": {"docker-compose.override.yaml", "docker-compose.override.yml"},
	"docker-compose.yml":  {"docker-compose.override.yaml", "docker-compose.override.yml"},
}

// ComposeFiles are the files compose reads for the stack: those its containers
// were made from, or, for a stack that is down, the ones it finds on its own:
// the first of the usual names and its override.
func ComposeFiles(st Stack) []string {
	if len(st.Files) > 0 {
		return st.Files
	}
	for _, name := range composeFiles {
		if isFile(filepath.Join(st.Dir, name)) {
			out := []string{filepath.Join(st.Dir, name)}
			for _, o := range overrideFiles[name] {
				if isFile(filepath.Join(st.Dir, o)) {
					return append(out, filepath.Join(st.Dir, o))
				}
			}
			return out
		}
	}
	return nil
}

// EnvFiles are the env files compose reads: those named by the containers, or
// the .env beside the compose file.
func EnvFiles(st Stack) []string {
	if env := st.query.EnvFile; len(env) > 0 {
		out := make([]string, len(env))
		for i, p := range env {
			out[i] = absolute(st.Dir, p)
		}
		return out
	}
	if p := filepath.Join(st.Dir, ".env"); isFile(p) {
		return []string{p}
	}
	return nil
}

func absolute(dir, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(dir, p)
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// FilesOf lists the files of the stack that exist. Those inside its directory
// can be edited.
func FilesOf(st Stack) []File {
	root, err := filepath.EvalSymlinks(st.Dir)
	if err != nil {
		return nil
	}
	var out []File
	add := func(kind FileKind, path string) {
		path = absolute(st.Dir, path)
		real, err := filepath.EvalSymlinks(path)
		if err != nil || !isFile(real) {
			return
		}
		f := File{Kind: kind, Path: path, Real: real, Name: path}
		if rel, err := filepath.Rel(root, real); err == nil && !strings.HasPrefix(rel, "..") {
			if rel, err := filepath.Rel(st.Dir, path); err == nil && !strings.HasPrefix(rel, "..") {
				f.Name, f.Editable = rel, true
			}
		}
		if !slices.ContainsFunc(out, func(o File) bool { return o.Path == f.Path }) {
			out = append(out, f)
		}
	}
	for _, p := range ComposeFiles(st) {
		add(KindCompose, p)
	}
	for _, p := range EnvFiles(st) {
		add(KindEnv, p)
	}
	return out
}

// FileNamed finds one of the stack's files by the name FilesOf gave it.
func FileNamed(st Stack, name string) (File, bool) {
	for _, f := range FilesOf(st) {
		if f.Name == name {
			return f, true
		}
	}
	return File{}, false
}
