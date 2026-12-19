package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/docker"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/textdiff"
)

const (
	// maxFile is the largest file that is read or written.
	maxFile = 1 << 20
	// keepBackups is how many earlier copies of a file are kept.
	keepBackups = 20
)

// stack finds the stack the server names, as for a job.
func (s *service) stack(ctx context.Context, project, dir string) (stacks.Stack, error) {
	containers, err := docker.New(s.host.DockerSocket).ComposeContainers(ctx)
	if err != nil {
		return stacks.Stack{}, status.Error(codes.Unavailable, err.Error())
	}
	st, found := s.finder.Find(ctx, containers, project, dir)
	if !found {
		return stacks.Stack{}, status.Error(codes.NotFound, "this agent has no such stack in its stack directories")
	}
	return st, nil
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func protoFile(f stacks.File) *agentpb.StackFile {
	out := &agentpb.StackFile{Name: f.Name, Kind: string(f.Kind), Editable: f.Editable}
	if info, err := os.Stat(f.Real); err == nil {
		out.Size = info.Size()
	}
	return out
}

// ListFiles implements the Agent service.
func (s *service) ListFiles(ctx context.Context, req *agentpb.ListFilesRequest) (*agentpb.ListFilesResponse, error) {
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	out := &agentpb.ListFilesResponse{}
	for _, f := range stacks.FilesOf(st) {
		out.Files = append(out.Files, protoFile(f))
	}
	return out, nil
}

// file finds one of the stack's files by name. Only a file the stack's own
// configuration names, inside its directory, can be read or written: nothing the
// caller sends is a path.
func file(st stacks.Stack, name string) (stacks.File, error) {
	f, ok := stacks.FileNamed(st, name)
	switch {
	case !ok:
		return f, status.Error(codes.InvalidArgument, "the stack has no such file")
	case !f.Editable:
		return f, status.Error(codes.PermissionDenied, "that file is outside the stack's directory")
	}
	return f, nil
}

func readFile(f stacks.File) ([]byte, error) {
	info, err := os.Stat(f.Real)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if info.Size() > maxFile {
		return nil, status.Errorf(codes.FailedPrecondition, "the file is larger than %d bytes", maxFile)
	}
	b, err := os.ReadFile(f.Real)
	if err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}
	return b, nil
}

// ReadFile implements the Agent service.
func (s *service) ReadFile(ctx context.Context, req *agentpb.FileRequest) (*agentpb.ReadFileResponse, error) {
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	f, err := file(st, req.GetFile())
	if err != nil {
		return nil, err
	}
	b, err := readFile(f)
	if err != nil {
		return nil, err
	}
	return &agentpb.ReadFileResponse{File: protoFile(f), Content: b, Hash: hashOf(b)}, nil
}

func validContent(b []byte) error {
	switch {
	case len(b) > maxFile:
		return status.Errorf(codes.InvalidArgument, "the file is larger than %d bytes", maxFile)
	case bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b):
		return status.Error(codes.InvalidArgument, "the file is not text")
	}
	return nil
}

func checkProfiles(profiles []string) error {
	if len(profiles) > maxProfiles {
		return status.Error(codes.InvalidArgument, "too many profiles")
	}
	for _, p := range profiles {
		if !stacks.ValidProfile(p) {
			return status.Errorf(codes.InvalidArgument, "invalid profile name %q", p)
		}
	}
	return nil
}

// planned is what compose says of the files as they are and as they would be.
type planned struct {
	plan                stacks.Plan
	current, next       stacks.Hashes
	currentErr, nextErr error
}

// compute works out what applying does to the stack with rep in place of one of
// its files, if given. Compose is given the files explicitly: with a file on
// standard input it would not look for the others.
func (s *service) compute(ctx context.Context, st stacks.Stack, profiles []string, rep *docker.Replacement) planned {
	q := st.Query()
	q.Files = stacks.ComposeFiles(st)
	var p planned
	p.current, p.currentErr = s.compose.Hashes(ctx, q, profiles, nil)
	p.next = p.current
	if rep != nil {
		p.next, p.nextErr = s.compose.Hashes(ctx, q, profiles, rep)
	} else {
		p.nextErr = p.currentErr
	}
	if p.nextErr == nil {
		var shape stacks.Shape
		if shape, p.nextErr = s.compose.Shape(ctx, q, rep); p.nextErr == nil {
			p.plan = stacks.MakePlan(st, p.current, p.next, shape, s.composeVersion(ctx))
		}
	}
	return p
}

// composeVersion is this host's Compose, asked once: it changes only with the
// agent's image.
func (s *service) composeVersion(ctx context.Context) string {
	s.versionMu.Lock()
	defer s.versionMu.Unlock()
	if s.version == "" {
		if v, err := s.compose.Version(ctx); err == nil {
			s.version = v
		}
	}
	return s.version
}

func replacement(f stacks.File, content []byte) *docker.Replacement {
	return &docker.Replacement{Path: f.Path, Content: content, Env: f.Kind == stacks.KindEnv}
}

// PreviewFile implements the Agent service.
func (s *service) PreviewFile(ctx context.Context, req *agentpb.WriteFileRequest) (*agentpb.PreviewFileResponse, error) {
	if err := errors.Join(checkProfiles(req.GetProfiles()), validContent(req.GetContent())); err != nil {
		return nil, err
	}
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	out := &agentpb.PreviewFileResponse{StackState: st.State()}
	var rep *docker.Replacement
	if req.GetFile() != "" {
		f, err := file(st, req.GetFile())
		if err != nil {
			return nil, err
		}
		old, err := readFile(f)
		if err != nil {
			return nil, err
		}
		out.Hash = hashOf(old)
		out.Diff = textdiff.Unified("a/"+f.Name, "b/"+f.Name, string(old), string(req.GetContent()))
		rep = replacement(f, req.GetContent())
	}
	p := s.compute(ctx, st, req.GetProfiles(), rep)
	if p.currentErr != nil {
		out.CurrentError = shorten(p.currentErr.Error())
	}
	if p.nextErr != nil {
		out.Error = shorten(p.nextErr.Error())
		return out, nil
	}
	for _, sp := range p.plan.Services {
		out.Services = append(out.Services, &agentpb.ServicePlan{
			Name: sp.Name, Change: string(sp.Change), Drifted: sp.Drifted, Because: sp.Because, ForeignVersion: sp.Foreign, Linked: sp.Linked,
		})
	}
	out.Unset, out.Plan, out.NeedsConfirmation = p.plan.Unset, p.plan.ID, p.plan.NeedsConfirmation()
	return out, nil
}

func shorten(s string) string {
	r := []rune(s)
	if len(r) > 1000 {
		return string(r[:1000])
	}
	return s
}

// WriteFile implements the Agent service. The previous content is copied away
// first, and the new written beside the file and renamed over it, so a failure
// leaves the file as it was.
func (s *service) WriteFile(ctx context.Context, req *agentpb.WriteFileRequest) (*agentpb.WriteFileResponse, error) {
	if err := errors.Join(checkProfiles(req.GetProfiles()), validContent(req.GetContent())); err != nil {
		return nil, err
	}
	if req.GetFile() == "" || req.GetBaseHash() == "" {
		return nil, status.Error(codes.InvalidArgument, "a save names the file and the hash of what was edited")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	// A job reads these files as it goes, and an update edits them: a save
	// between its steps would be half in it.
	if s.runner.Running(st.Dir + "\x00" + st.Project) {
		return nil, status.Error(codes.Aborted, "a job is running for this stack: save when it has finished")
	}
	f, err := file(st, req.GetFile())
	if err != nil {
		return nil, err
	}
	old, err := readFile(f)
	if err != nil {
		return nil, err
	}
	if hashOf(old) != req.GetBaseHash() {
		return nil, status.Error(codes.FailedPrecondition, "the file has changed since it was opened: open it again")
	}
	if bytes.Equal(old, req.GetContent()) {
		return &agentpb.WriteFileResponse{Hash: hashOf(old)}, nil
	}
	// A file compose cannot read is never saved: the stack could not be listed
	// or brought up from it.
	if p := s.compute(ctx, st, req.GetProfiles(), replacement(f, req.GetContent())); p.nextErr != nil {
		return nil, status.Errorf(codes.InvalidArgument, "compose cannot read the files with this change: %s", shorten(p.nextErr.Error()))
	}
	backup, err := s.backup(st, f, old)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "could not keep a copy of the file, so it was not saved: %v", err)
	}
	write := replaceFile
	if s.bindMounted(ctx, f) {
		// The container holds the file itself, not its name: a new file renamed
		// over it would leave the container with the old one.
		write = writeInPlace
	}
	if err := write(f.Real, req.GetContent()); err != nil {
		return nil, status.Errorf(codes.PermissionDenied, "could not write the file: %v", err)
	}
	return &agentpb.WriteFileResponse{Hash: hashOf(req.GetContent()), Backup: backup}, nil
}

// bindMounted reports whether any container has the file itself bind mounted.
func (s *service) bindMounted(ctx context.Context, f stacks.File) bool {
	containers, err := docker.New(s.host.DockerSocket).ComposeContainers(ctx)
	if err != nil {
		return true // writing in place is safe whether or not it was needed
	}
	for _, c := range containers {
		for _, m := range c.Mounts {
			if m.Type == "bind" && (m.Source == f.Real || m.Source == f.Path) {
				return true
			}
		}
	}
	return false
}

// writeInPlace writes over the file, keeping its inode, mode and owner. It is
// not atomic, so it is for files a container has mounted; the copy of the old
// content is made before.
func writeInPlace(path string, content []byte) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0) //nolint:gosec // a file of the stack, named by its own configuration
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if _, err = f.Write(content); err != nil {
		return err
	}
	return f.Sync()
}

// backup copies the content away, in the agent's data directory where only the
// agent's user can read it, and returns where. Old copies beyond keepBackups go.
func (s *service) backup(st stacks.Stack, f stacks.File, content []byte) (string, error) {
	dir := s.backupDir(st)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	prefix := safeName(f.Name) + "."
	path := filepath.Join(dir, prefix+time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return path, nil //nolint:nilerr // the copy is made; tidying is not worth failing a save
	}
	var mine []string
	for _, e := range entries {
		if _, ok := backupID(e.Name(), prefix); ok {
			mine = append(mine, e.Name())
		}
	}
	slices.Sort(mine) // the time sorts them
	for len(mine) > keepBackups {
		if err := os.Remove(filepath.Join(dir, mine[0])); err != nil {
			break
		}
		mine = mine[1:]
	}
	return path, nil
}

func (s *service) backupDir(st stacks.Stack) string {
	sum := sha256.Sum256([]byte(st.Dir + "\x00" + st.Project))
	return filepath.Join(s.agent.dir, "backups", safeName(st.Project)+"-"+hex.EncodeToString(sum[:4]))
}

var backupStamp = regexp.MustCompile(`^\d{8}T\d{6}\.\d{9}Z$`)

// backupID is the part of a backup's file name after the file's own, if the name
// is one of this file's copies and not another file's whose name begins the same.
func backupID(name, prefix string) (string, bool) {
	id, ok := strings.CutPrefix(name, prefix)
	return id, ok && backupStamp.MatchString(id)
}

// ListBackups implements the Agent service.
func (s *service) ListBackups(ctx context.Context, req *agentpb.FileRequest) (*agentpb.ListBackupsResponse, error) {
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	f, err := file(st, req.GetFile())
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.backupDir(st))
	out := &agentpb.ListBackupsResponse{}
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "read the copies: %v", err)
	}
	for _, e := range entries {
		id, ok := backupID(e.Name(), safeName(f.Name)+".")
		if !ok {
			continue
		}
		at, err := time.Parse("20060102T150405.000000000Z", id)
		info, ierr := e.Info()
		if err != nil || ierr != nil {
			continue
		}
		out.Backups = append(out.Backups, &agentpb.Backup{Id: id, Time: at.Unix(), Size: info.Size()})
	}
	slices.SortFunc(out.Backups, func(a, b *agentpb.Backup) int { return strings.Compare(b.Id, a.Id) })
	return out, nil
}

// ReadBackup implements the Agent service. The ID is checked against the shape
// the agent gives them: nothing the caller sends is a path.
func (s *service) ReadBackup(ctx context.Context, req *agentpb.ReadBackupRequest) (*agentpb.ReadBackupResponse, error) {
	st, err := s.stack(ctx, req.GetProject(), req.GetDir())
	if err != nil {
		return nil, err
	}
	f, err := file(st, req.GetFile())
	if err != nil {
		return nil, err
	}
	if !backupStamp.MatchString(req.GetId()) {
		return nil, status.Error(codes.InvalidArgument, "not a copy's ID")
	}
	b, err := os.ReadFile(filepath.Join(s.backupDir(st), safeName(f.Name)+"."+req.GetId())) //nolint:gosec // the name is built from checked parts
	if errors.Is(err, os.ErrNotExist) {
		return nil, status.Error(codes.InvalidArgument, "no such copy")
	} else if err != nil {
		return nil, status.Errorf(codes.Internal, "read the copy: %v", err)
	}
	at, _ := time.Parse("20060102T150405.000000000Z", req.GetId())
	return &agentpb.ReadBackupResponse{Backup: &agentpb.Backup{Id: req.GetId(), Time: at.Unix(), Size: int64(len(b))}, Content: b}, nil
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, s)
}

// replaceFile writes content to a new file beside path, with the mode and, as
// far as the agent may, the owner of the old one, and renames it into place.
func replaceFile(path string, content []byte) (err error) {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".vgst-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(tmp.Name()))
		}
	}()
	if _, err = tmp.Write(content); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err = tmp.Chmod(info.Mode().Perm()); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		// Only possible as root or as the owner; the file keeps the agent's
		// own user otherwise.
		_ = tmp.Chown(int(st.Uid), int(st.Gid))
	}
	if err = tmp.Sync(); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
