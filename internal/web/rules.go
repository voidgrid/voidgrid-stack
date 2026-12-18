package web

import (
	"net/http"
	"strings"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/auth"
	"github.com/voidgrid/voidgrid-stack/internal/fleet"
	"github.com/voidgrid/voidgrid-stack/internal/rules"
)

type rulesData struct {
	Rules  []rules.Rule
	Scopes []rules.Scope
	// Broken are the rules a host could not evaluate, with the host.
	Broken []brokenRule
}

type brokenRule struct {
	Host string
	fleet.RuleError
}

// rulesPage lists the rules, each with its form.
func (u *ui) rulesPage(w http.ResponseWriter, r *http.Request) {
	rs, err := u.fleet.Rules(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	data := rulesData{Rules: rs, Scopes: rules.Scopes}
	if hosts, err := u.fleet.Stacks(r.Context()); err == nil {
		for _, h := range hosts {
			for _, e := range h.RuleErrors {
				data.Broken = append(data.Broken, brokenRule{Host: h.Host.Name, RuleError: e})
			}
		}
	}
	notice := ""
	switch r.FormValue("done") {
	case "saved":
		notice = "Saved. The hosts check their stacks against it now."
	case "deleted":
		notice = "Deleted, with any waivers that named it."
	case "restored":
		notice = "The rules that came with the program are back as they were made. Your own rules stay."
	}
	u.render(w, r, http.StatusOK, "rules", page{Title: "Rules", Nav: "rules", Notice: notice, Data: data})
}

// saveRule creates or changes a rule.
func (u *ui) saveRule(w http.ResponseWriter, r *http.Request) {
	who, _ := auth.From(r.Context())
	rule := rules.Rule{
		ID: strings.TrimSpace(r.PostFormValue("id")), Title: strings.TrimSpace(r.PostFormValue("title")),
		Scope: rules.Scope(r.PostFormValue("scope")), Check: strings.TrimSpace(r.PostFormValue("check")),
		Message: strings.TrimSpace(r.PostFormValue("message")), Enabled: r.PostFormValue("enabled") == "yes",
	}
	if all, err := u.fleet.Rules(r.Context()); err == nil {
		for _, old := range all {
			if old.ID == rule.ID {
				rule.Builtin = old.Builtin
			}
		}
	}
	if err := u.fleet.SaveRule(r.Context(), rule); err != nil {
		u.problem(w, r, "Could not save the rule", "/rules", err)
		return
	}
	u.auth.Audit(r, who.Name, "rule.saved", rule.ID)
	http.Redirect(w, r, "/rules?done=saved", http.StatusSeeOther)
}

// deleteRule removes a rule.
func (u *ui) deleteRule(w http.ResponseWriter, r *http.Request) {
	who, _ := auth.From(r.Context())
	id := r.PostFormValue("id")
	if err := u.fleet.RemoveRule(r.Context(), id); err != nil {
		u.problem(w, r, "Could not delete the rule", "/rules", err)
		return
	}
	u.auth.Audit(r, who.Name, "rule.deleted", id)
	http.Redirect(w, r, "/rules?done=deleted", http.StatusSeeOther)
}

// restoreRules puts the rules that came with the program back.
func (u *ui) restoreRules(w http.ResponseWriter, r *http.Request) {
	who, _ := auth.From(r.Context())
	if err := u.fleet.RestoreRules(r.Context()); err != nil {
		u.problem(w, r, "Could not restore the rules", "/rules", err)
		return
	}
	u.auth.Audit(r, who.Name, "rules.restored", "")
	http.Redirect(w, r, "/rules?done=restored", http.StatusSeeOther)
}

// waive records that a rule is broken on purpose.
func (u *ui) waive(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	back := u.stackURL(ref.HostID, ref.Project, ref.Dir)
	who, _ := auth.From(r.Context())
	var expires time.Time
	if day := strings.TrimSpace(r.PostFormValue("expires")); day != "" {
		d, err := time.Parse(time.DateOnly, day)
		if err != nil {
			u.problem(w, r, "Could not waive", back, fleetInvalid("the date is year-month-day, such as 2027-03-31"))
			return
		}
		expires = d.Add(24*time.Hour - time.Second) // the whole of that day
	}
	wv, err := u.fleet.Waive(r.Context(), fleet.WaiverRequest{
		HostID: ref.HostID, Project: ref.Project, Dir: ref.Dir, Rule: r.PostFormValue("rule"), Service: r.PostFormValue("service"),
		Reason: r.PostFormValue("reason"), Expires: expires, Actor: who.Name,
	})
	if err != nil {
		u.problem(w, r, "Could not waive", back, err)
		return
	}
	u.auth.Audit(r, who.Name, "waiver.created", ref.Project+" "+wv.Rule+" "+wv.Service)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// unwaive removes a waiver.
func (u *ui) unwaive(w http.ResponseWriter, r *http.Request) {
	ref := u.refOf(r)
	back := u.stackURL(ref.HostID, ref.Project, ref.Dir)
	who, _ := auth.From(r.Context())
	wv, err := u.fleet.Unwaive(r.Context(), r.PostFormValue("id"))
	if err != nil {
		u.problem(w, r, "Could not remove the waiver", back, err)
		return
	}
	u.auth.Audit(r, who.Name, "waiver.removed", wv.Project+" "+wv.Rule+" "+wv.Service)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func fleetInvalid(msg string) error { return fleetErr{msg} }

type fleetErr struct{ msg string }

func (e fleetErr) Error() string { return e.msg }
func (e fleetErr) Unwrap() error { return fleet.ErrInvalid }
