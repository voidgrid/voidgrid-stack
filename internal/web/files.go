package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
)

// stackFilesData is what the stack page shows of the files, and of how the
// stack differs from them.
type stackFilesData struct {
	Files []fleetFile
	// Differs lists the services whose containers were made from other
	// configuration than the files give now.
	Differs  []string
	ApplyURL string
}

type fleetFile struct {
	fleet.FileInfo
	URL string
}

func editURL(host string, s stacks.Stack, file string) string {
	return "/stack/edit?" + url.Values{"host": {host}, "project": {s.Project}, "dir": {s.Dir}, "file": {file}}.Encode()
}

// filesFor lists the files and the services that differ. It is best effort: a
// stack page with no files is better than none.
func (u *ui) filesFor(r *http.Request, host string, s stacks.Stack) stackFilesData {
	var out stackFilesData
	ref := fleet.FileRef{HostID: host, Project: s.Project, Dir: s.Dir}
	if files, err := u.fleet.Files(r.Context(), ref); err == nil {
		for _, f := range files {
			ff := fleetFile{FileInfo: f}
			if f.Editable {
				ff.URL = editURL(host, s, f.Name)
			}
			out.Files = append(out.Files, ff)
		}
	}
	if s.State() != stacks.StateDown {
		if pv, err := u.fleet.PreviewFile(r.Context(), ref, ""); err == nil && pv.Error == "" {
			out.Differs = pv.Changed()
			out.ApplyURL = "/stack/apply?" + url.Values{"host": {host}, "project": {s.Project}, "dir": {s.Dir}}.Encode()
		}
	}
	return out
}

type editData struct {
	HostID, Host, Project, Dir string
	File, Kind                 string
	Content, Hash, EOL         string
	Review                     *fleet.Preview
	// Backups are earlier copies, each linking to the editor with that copy
	// in place of the file's content. Restoring is a save like any other.
	Backups  []backupLink
	StackURL string
	Down     bool
}

// eolOf notes the line ending style of the file as it was opened, so that a
// browser, which sends every line break as CRLF, does not change it.
func eolOf(content string) string {
	if strings.Contains(content, "\r\n") {
		return "crlf"
	}
	return "lf"
}

func fromBrowser(content, eol string) string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	if eol == "crlf" {
		content = strings.ReplaceAll(content, "\n", "\r\n")
	}
	return content
}

func (u *ui) refOf(r *http.Request) fleet.FileRef {
	return fleet.FileRef{
		HostID: r.FormValue("host"), Project: r.FormValue("project"), Dir: r.FormValue("dir"), File: r.FormValue("file"),
	}
}

// problem shows what went wrong with a file or an apply.
func (u *ui) problem(w http.ResponseWriter, r *http.Request, title, back string, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, fleet.ErrBusy), errors.Is(err, fleet.ErrChanged), errors.Is(err, fleet.ErrConfirm):
		status = http.StatusConflict
	case errors.Is(err, fleet.ErrInvalid):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, fleet.ErrNoStack), errors.Is(err, fleet.ErrNoHost):
		status = http.StatusNotFound
	case !errors.Is(err, fleet.ErrAgent):
		fail(w, err)
		return
	}
	u.render(w, r, status, "error", page{Title: title, Nav: "stacks", Error: err.Error(), Data: back})
}

type backupLink struct {
	fleet.BackupInfo
	URL string
}

// opened is what the editor knows of the file as it was opened.
type opened struct{ kind, hash, eol string }

func (u *ui) editPage(w http.ResponseWriter, r *http.Request, ref fleet.FileRef, o opened, text string, review *fleet.Preview, notice string) {
	host, stack, ok, err := u.find(r)
	switch {
	case err != nil:
		fail(w, err)
		return
	case !ok:
		http.Error(w, "no such stack", http.StatusNotFound)
		return
	}
	data := editData{
		HostID: ref.HostID, Host: host.Host.Name, Project: stack.Project, Dir: stack.Dir, File: ref.File, Kind: o.kind,
		Content: text, Hash: o.hash, EOL: o.eol, Review: review, Backups: u.backupLinks(r, ref),
		StackURL: u.stackURL(ref.HostID, stack.Project, stack.Dir), Down: stack.State() == stacks.StateDown,
	}
	u.render(w, r, http.StatusOK, "edit", page{Title: "Edit " + ref.File, Nav: "stacks", Notice: notice, Data: data})
}

// backupLinks lists the kept copies. Best effort: an editor with no list is
// better than none.
func (u *ui) backupLinks(r *http.Request, ref fleet.FileRef) []backupLink {
	list, err := u.fleet.Backups(r.Context(), ref)
	if err != nil {
		return nil
	}
	out := make([]backupLink, len(list))
	for i, b := range list {
		out[i] = backupLink{BackupInfo: b, URL: "/stack/edit?" + url.Values{"host": {ref.HostID}, "project": {ref.Project}, "dir": {ref.Dir}, "file": {ref.File}, "backup": {b.ID}}.Encode()}
	}
	return out
}

// edit opens a file in the editor.
func (u *ui) edit(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	c, err := u.fleet.File(r.Context(), ref)
	if err != nil {
		u.problem(w, r, "Could not open the file", u.stackURL(ref.HostID, ref.Project, ref.Dir), err)
		return
	}
	notice := ""
	if r.FormValue("saved") == "1" {
		notice = "Saved. The agent keeps a copy of the file as it was."
	}
	text := c.Content
	if id := r.FormValue("backup"); id != "" {
		// The copy takes the file's place in the editor; the file's own hash
		// stays, so saving checks nothing changed meanwhile.
		b, err := u.fleet.Backup(r.Context(), ref, id)
		if err != nil {
			u.problem(w, r, "Could not open the copy", u.stackURL(ref.HostID, ref.Project, ref.Dir), err)
			return
		}
		text = b.Content
		notice = "This is the copy from " + b.Time.Format("2006-01-02 15:04:05 MST") + ", not the file. Review the change to see what restoring it does."
	}
	u.editPage(w, r, ref, opened{c.Kind, c.Hash, eolOf(c.Content)}, text, nil, notice)
}

// review shows what saving the edited text would do, and asks.
func (u *ui) review(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	text := fromBrowser(r.PostFormValue("content"), r.PostFormValue("eol"))
	pv, err := u.fleet.PreviewFile(r.Context(), ref, text)
	if err != nil {
		u.problem(w, r, "Could not review the change", u.stackURL(ref.HostID, ref.Project, ref.Dir), err)
		return
	}
	o := opened{hash: r.PostFormValue("base_hash"), eol: r.PostFormValue("eol")}
	if files, err := u.fleet.Files(r.Context(), ref); err == nil {
		for _, f := range files {
			if f.Name == ref.File {
				o.kind = f.Kind
			}
		}
	}
	u.editPage(w, r, ref, o, text, &pv, "")
}

// save writes the reviewed text, and applies it if asked.
func (u *ui) save(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	back := u.stackURL(ref.HostID, ref.Project, ref.Dir)
	text := fromBrowser(r.PostFormValue("content"), r.PostFormValue("eol"))
	who, _ := auth.From(r.Context())
	if r.PostFormValue("apply") != "" {
		job, err := u.fleet.SaveAndApply(r.Context(), ref, text, r.PostFormValue("base_hash"), fleet.JobRequest{
			HostID: ref.HostID, Project: ref.Project, Dir: ref.Dir, Actor: who.Name,
			Plan: r.PostFormValue("plan"), Confirmed: r.PostFormValue("confirmed") == "yes",
		})
		if err != nil {
			u.problem(w, r, "Could not save and apply", back, err)
			return
		}
		u.auth.Audit(r, who.Name, "file.saved", job.HostName+" "+ref.Project+" "+ref.File)
		u.auth.Audit(r, who.Name, "job.started", job.HostName+" "+job.Project+" "+job.Action)
		http.Redirect(w, r, "/jobs/"+job.ID, http.StatusSeeOther)
		return
	}
	if _, err := u.fleet.SaveFile(r.Context(), ref, text, r.PostFormValue("base_hash")); err != nil {
		u.problem(w, r, "Could not save", back, err)
		return
	}
	u.auth.Audit(r, who.Name, "file.saved", ref.Project+" "+ref.File)
	http.Redirect(w, r, "/stack/edit?"+url.Values{"host": {ref.HostID}, "project": {ref.Project}, "dir": {ref.Dir}, "file": {ref.File}, "saved": {"1"}}.Encode(), http.StatusSeeOther)
}

type applyData struct {
	HostID, Host, Project, Dir string
	Review                     fleet.Preview
	Changed                    []string
	StackURL                   string
}

// applyPage shows what applying the stack's files as they are would do.
func (u *ui) applyPage(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	back := u.stackURL(ref.HostID, ref.Project, ref.Dir)
	host, stack, ok, err := u.find(r)
	switch {
	case err != nil:
		fail(w, err)
		return
	case !ok:
		http.Error(w, "no such stack", http.StatusNotFound)
		return
	}
	pv, err := u.fleet.PreviewFile(r.Context(), ref, "")
	if err != nil {
		u.problem(w, r, "Could not review the apply", back, err)
		return
	}
	u.render(w, r, http.StatusOK, "apply", page{Title: "Apply " + stack.Project, Nav: "stacks", Data: applyData{
		HostID: ref.HostID, Host: host.Host.Name, Project: stack.Project, Dir: stack.Dir, Review: pv, Changed: pv.Changed(), StackURL: back,
	}})
}

// apply starts the reviewed apply.
func (u *ui) apply(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	who, _ := auth.From(r.Context())
	job, err := u.fleet.Apply(r.Context(), fleet.JobRequest{
		HostID: ref.HostID, Project: ref.Project, Dir: ref.Dir, Actor: who.Name,
		Plan: r.PostFormValue("plan"), Confirmed: r.PostFormValue("confirmed") == "yes",
	})
	if err != nil {
		u.problem(w, r, "Could not apply", u.stackURL(ref.HostID, ref.Project, ref.Dir), err)
		return
	}
	u.auth.Audit(r, who.Name, "job.started", job.HostName+" "+job.Project+" "+job.Action)
	http.Redirect(w, r, "/jobs/"+job.ID, http.StatusSeeOther)
}
