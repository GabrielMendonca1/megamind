package engine

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"megamind/node/internal/remote"
)

// The owner's spaces on this computer, for the personal area (a personal agent,
// among others): list, create, rename, delete and change who sees them.
// Spaces live in the Megamind Desktop (its spaces and the "mm.spaces"
// bindings to company Spaces), so mm hands each command to the Desktop on
// the event stream (handle personal_spaces) and answers what it reports.
// Without a Desktop that takes the handle, the command fails with no_desktop.

// HandlePersonalSpaces is the App handle for PersonalSpacesEvent.
const HandlePersonalSpaces = "personal_spaces"

const (
	personalSpacesWait = 25 * time.Second
	personalSpacesMax  = 100
)

// PersonalSpacesEvent asks the Desktop to run one space operation for the
// account. It answers on POST /v1/device-commands/{id}/result with data.
type PersonalSpacesEvent struct {
	ID        string            `json:"id"`
	Op        string            `json:"op"`
	Account   string            `json:"account"`
	Args      PersonalSpaceArgs `json:"args"`
	ExpiresAt time.Time         `json:"expires_at"`
}

// PersonalSpaceArgs are the arguments of a space operation.
type PersonalSpaceArgs struct {
	Op         string `json:"op,omitempty"`
	Space      string `json:"space,omitempty"`
	Name       string `json:"name,omitempty"`
	Folder     string `json:"folder,omitempty"`
	Visibility string `json:"visibility,omitempty"`
	Company    string `json:"company,omitempty"`
	Project    string `json:"project,omitempty"`
	Branch     string `json:"branch,omitempty"`
}

// PersonalSpace is one space as the Desktop reports it.
type PersonalSpace struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Folder     string `json:"folder,omitempty"`
	Branch     string `json:"branch,omitempty"`
	Machine    string `json:"machine,omitempty"`
	Active     bool   `json:"active,omitempty"`
	Status     string `json:"status,omitempty"`
	Tabs       int    `json:"tabs"`
	Visibility string `json:"visibility"`
	Company    string `json:"company,omitempty"`
	Project    string `json:"project,omitempty"`
	HubSpace   string `json:"hub_space_id,omitempty"`
}

var (
	personalSpaceID   = regexp.MustCompile(`^[A-Za-z0-9_./:-]{1,128}$`)
	personalSpaceWord = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	personalSpaceOps  = map[string]bool{"create": true, "rename": true, "delete": true, "visibility": true}
)

func plainSpaceName(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= 100 && plainSessionField(s, 100) && !localSecret(s)
}

// checkSpaceArgs validates the arguments of a space operation before the
// Desktop sees them.
func checkSpaceArgs(op string, a PersonalSpaceArgs) bool {
	if a.Space != "" && !personalSpaceID.MatchString(a.Space) {
		return false
	}
	if a.Name != "" && !plainSpaceName(a.Name) {
		return false
	}
	if a.Company != "" && !personalSpaceWord.MatchString(a.Company) || a.Project != "" && !personalSpaceWord.MatchString(a.Project) {
		return false
	}
	if a.Branch != "" && (!plainSessionField(a.Branch, 200) || strings.ContainsAny(a.Branch, " \t") || localSecret(a.Branch)) {
		return false
	}
	if a.Folder != "" && (!NativeFolder(a.Folder) || !plainSessionField(a.Folder, 1024)) {
		return false
	}
	if a.Visibility != "" && a.Visibility != "only_me" && a.Visibility != "company" {
		return false
	}
	// Sharing names the company and project of the company Space.
	shared := a.Visibility == "company"
	if shared && (a.Company == "" || a.Project == "") {
		return false
	}
	switch op {
	case "list":
		return a == PersonalSpaceArgs{}
	case "create":
		return a.Space == "" && a.Name != ""
	case "rename":
		return a.Space != "" && a.Name != "" && a.Visibility == "" && a.Folder == "" && a.Company == ""
	case "delete":
		return a.Space != "" && a.Name == "" && a.Visibility == "" && a.Folder == "" && a.Company == ""
	case "visibility":
		return a.Space != "" && a.Visibility != "" && a.Name == "" && a.Folder == ""
	}
	return false
}

// personalSpaces runs a "spaces" (list) or "space" (one operation) command.
func (e *Engine) personalSpaces(ctx context.Context, cmd remote.PersonalCommand) (any, string) {
	var a PersonalSpaceArgs
	if len(cmd.Args) > 0 && json.Unmarshal(cmd.Args, &a) != nil {
		return nil, "invalid_request"
	}
	op := a.Op
	if cmd.Kind == "spaces" {
		if op != "" {
			return nil, "invalid_request"
		}
		op = "list"
	} else if !personalSpaceOps[op] {
		return nil, "invalid_request"
	}
	a.Op = ""
	if !checkSpaceArgs(op, a) {
		return nil, "invalid_request"
	}
	if a.Folder != "" {
		folder, err := CanonicalFolder(a.Folder)
		if err != nil {
			return nil, "cwd_invalid"
		}
		a.Folder = folder
	}
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	if account == "" {
		return nil, "signed_out"
	}
	if e.Bus.HandlersFor(HandlePersonalSpaces) == 0 {
		return nil, "no_desktop"
	}
	id := "personal-" + cmd.ID
	ev := PersonalSpacesEvent{ID: id, Op: op, Account: account, Args: a, ExpiresAt: e.opt.Now().Add(personalSpacesWait)}
	res, ok := e.runners.offer(ctx, id, HandlePersonalSpaces, HandlePersonalSpaces, ev, personalSpacesWait)
	if !ok {
		return nil, "no_desktop"
	}
	if !res.OK {
		return nil, spaceErrorCode(res.Code)
	}
	return personalSpacesAnswer(op, res.Data)
}

// spaceErrorCode keeps the Desktop's known codes; anything else is a
// generic failure, never free text from the App.
func spaceErrorCode(code string) string {
	switch code {
	case "unknown_space", "account_changed", "not_shared", "already_shared", "sharing_unavailable", "not_owner",
		"unknown_project", "cwd_invalid", "invalid_request", "timeout", "remote_space":
		return code
	}
	return "execution_failed"
}

// personalSpacesAnswer re-encodes the Desktop's data with only the known fields.
func personalSpacesAnswer(op string, raw json.RawMessage) (any, string) {
	clean := func(s PersonalSpace) (PersonalSpace, bool) {
		if !personalSpaceID.MatchString(s.ID) {
			return s, false
		}
		if !plainSessionField(s.Name, 100) || localSecret(s.Name) {
			s.Name = ""
		}
		if !plainSessionField(s.Folder, 1024) || localSecret(s.Folder) {
			s.Folder = ""
		}
		if !plainSessionField(s.Branch, 200) || localSecret(s.Branch) {
			s.Branch = ""
		}
		if !personalSpaceWord.MatchString(s.Machine) {
			s.Machine = ""
		}
		switch s.Status {
		case "working", "blocked", "done", "idle":
		default:
			s.Status = ""
		}
		if s.Visibility != "company" {
			s.Visibility, s.Company, s.Project, s.HubSpace = "only_me", "", "", ""
		}
		if !personalSpaceWord.MatchString(s.Company) || !personalSpaceWord.MatchString(s.Project) {
			s.Company, s.Project = "", ""
		}
		if !personalSpaceID.MatchString(s.HubSpace) {
			s.HubSpace = ""
		}
		s.Tabs = min(max(s.Tabs, 0), 1000)
		return s, true
	}
	if op == "list" {
		var in struct {
			Spaces []PersonalSpace `json:"spaces"`
		}
		if json.Unmarshal(raw, &in) != nil {
			return nil, "execution_failed"
		}
		out := []PersonalSpace{}
		for _, s := range in.Spaces {
			if s, ok := clean(s); ok && len(out) < personalSpacesMax {
				out = append(out, s)
			}
		}
		return map[string]any{"spaces": out}, ""
	}
	var in struct {
		Space   *PersonalSpace `json:"space"`
		Deleted bool           `json:"deleted"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &in) != nil {
		return nil, "execution_failed"
	}
	out := map[string]any{"ok": true}
	if in.Space != nil {
		if s, ok := clean(*in.Space); ok {
			out["space"] = s
		}
	}
	if op == "delete" {
		out["deleted"] = in.Deleted
	}
	return out, ""
}
