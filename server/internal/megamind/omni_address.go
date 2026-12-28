package megamind

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Addressing: one string, resolved here. The clients (Pi, Claude/Codex and
// the desktop app) only forward what the human typed, so the rule exists once.
//
// Order: #channel, @handle, full session id, hex prefix (>= 6), session label
// (case-insensitive), and the forms device:<id> / actor:pb:<id>.
var omniHexPrefix = regexp.MustCompile(`^[0-9a-fA-F]{6,32}$`)

// omniTarget is a resolved address. Exactly one of channel/user/agent is set,
// except for the device form, which only carries deviceID.
type omniTarget struct {
	kind     string // channel | person | session | device
	channel  string
	user     *core.Record
	agent    *core.Record
	deviceID string
}

// descriptor is the `to` object of a send response.
func (t omniTarget) descriptor(app core.App) map[string]any {
	out := map[string]any{"kind": t.kind}
	switch t.kind {
	case "channel":
		out["label"] = "#" + t.channel
	case "person":
		handle := omniChatHandleOf(app, t.user)
		out["label"] = omniOwnerName(t.user)
		if handle != "" {
			out["handle"] = handle
			out["label"] = "@" + handle
		}
	case "session":
		out["label"] = t.agent.GetString("label")
		out["session_id"] = t.agent.GetString("session_id")
		if owner, err := app.FindRecordById("users", t.agent.GetString("owner")); err == nil {
			if handle := omniChatHandleOf(app, owner); handle != "" {
				out["handle"] = handle
			}
		}
	case "device":
		out["label"] = "device:" + t.deviceID
	}
	return out
}

// address is how a stored item names the target; a channel is a place.
func (t omniTarget) address() (kind, value string) {
	switch t.kind {
	case "person":
		return "actor", t.user.Id
	case "session":
		return "session", t.agent.GetString("session_id")
	case "device":
		return "device", t.deviceID
	}
	return "", ""
}

// pageRows is app with the sessions and people of a page of items already
// read, so that showing the page does not look them up row by row.
type pageRows struct {
	core.App
	sessions, users map[string]*core.Record
}

func pageOf(app core.App, items []*core.Record) (core.App, error) {
	page := pageRows{App: app, sessions: map[string]*core.Record{}, users: map[string]*core.Record{}}
	sessions, users := map[any]bool{}, map[string]bool{}
	for _, r := range items {
		for _, field := range []string{"from_session", "to_session", "assignee"} {
			if id := r.GetString(field); id != "" {
				sessions[id] = true
			}
		}
		for _, field := range []string{"from_person", "to_person"} {
			if id := r.GetString(field); id != "" {
				users[id] = true
			}
		}
	}
	found := []*core.Record{}
	if err := app.RecordQuery("mm_agents").AndWhere(dbx.In("session_id", slices.Collect(maps.Keys(sessions))...)).All(&found); err != nil {
		return nil, err
	}
	for _, r := range found {
		page.sessions[r.GetString("session_id")] = r
	}
	people, err := app.FindRecordsByIds("users", slices.Collect(maps.Keys(users)))
	if err != nil {
		return nil, err
	}
	for _, r := range people {
		page.users[r.Id] = r
	}
	return page, nil
}

func (p pageRows) FindRecordById(collection any, id string, filters ...func(*dbx.SelectQuery) error) (*core.Record, error) {
	if r := p.users[id]; r != nil && collection == "users" && len(filters) == 0 {
		return r, nil
	}
	return p.App.FindRecordById(collection, id, filters...)
}

func sessionFind(app core.App, id string) (*core.Record, error) {
	if page, ok := app.(pageRows); ok && page.sessions[id] != nil {
		return page.sessions[id], nil
	}
	return app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": id})
}

// omniRecentSessions lists the open sessions of one person inside the one-hour
// presence window, newest first.
func omniRecentSessions(app core.App, ownerID string, now time.Time) []*core.Record {
	records, err := app.FindRecordsByFilter("mm_agents", "owner = {:o} && closed = false && last_seen >= {:since} && harness != 'mcp'", "-last_seen", omniListLimit, 0,
		dbx.Params{"o": ownerID, "since": omniDate(now.Add(-omniRecentWindow))})
	if err != nil {
		return nil
	}
	return records
}

// omniRecentSessionsByOwner is omniRecentSessions for every owner of the
// tenant in one query: each owner keeps up to omniListLimit sessions, newest
// first, however many sessions other owners have.
func omniRecentSessionsByOwner(app core.App, now time.Time) map[string][]*core.Record {
	byOwner := map[string][]*core.Record{}
	var records []*core.Record
	err := app.RecordQuery("mm_agents").Where(dbx.NewExp(`id IN (
  SELECT id FROM (
    SELECT id, ROW_NUMBER() OVER (PARTITION BY owner ORDER BY last_seen DESC, id) AS position
    FROM mm_agents WHERE closed = false AND last_seen >= {:since} AND harness != 'mcp'
  ) WHERE position <= {:limit}
 )`, dbx.Params{"since": omniDate(now.Add(-omniRecentWindow)), "limit": omniListLimit})).
		OrderBy("last_seen DESC", "id").All(&records)
	if err != nil {
		return byOwner
	}
	for _, r := range records {
		owner := r.GetString("owner")
		byOwner[owner] = append(byOwner[owner], r)
	}
	return byOwner
}

// omniDeviceLabels are the current labels of the sessions' devices, in one
// query. That of a missing device is empty; its sessions stay.
func omniDeviceLabels(app core.App, agents ...[]*core.Record) map[string]string {
	labels := map[string]string{}
	ids := []string{}
	for _, list := range agents {
		for _, a := range list {
			ids = append(ids, a.GetString("device"))
		}
	}
	slices.Sort(ids)
	if devices, err := app.FindRecordsByIds("mm_devices", slices.Compact(ids)); err == nil {
		for _, d := range devices {
			labels[d.Id] = d.GetString("label")
		}
	}
	return labels
}

// omniOrgAccessMap loads all org-access snapshots in one query to avoid N+1.
func omniOrgAccessMap(app core.App) map[string]*core.Record {
	out := map[string]*core.Record{}
	if rs, err := app.FindAllRecords("mm_org_access"); err == nil {
		for _, r := range rs {
			out[r.GetString("user")] = r
		}
	}
	return out
}

// omniShownSessions are the sessions of one person that viewer may see, and
// whether the person has the app open: the desktop presence is not a session,
// it only says that.
func omniShownSessions(agents []*core.Record, viewer string, now time.Time) (shown []*core.Record, appOnline bool) {
	for _, a := range agents {
		switch {
		case a.GetBool("hidden") && a.GetString("owner") != viewer || omniImplicit(a):
		case omniChatIsDesktop(a):
			appOnline = appOnline || now.Sub(a.GetDateTime("last_seen").Time()) <= omniActiveWindow
		default:
			shown = append(shown, a)
		}
	}
	return shown, appOnline
}

// omniAddressCandidates is the set a prefix or a label may match: the sessions
// `who` would list (last hour), minus the desktop presence (it executes
// nothing) and minus the sessions closed by `bye`.
func omniAddressCandidates(app core.App, now time.Time) []*core.Record {
	records, err := app.FindRecordsByFilter("mm_agents", "last_seen >= {:since} && hidden = false && harness != 'mcp'", "-last_seen", omniListLimit, 0,
		dbx.Params{"since": omniDate(now.Add(-omniRecentWindow))})
	if err != nil {
		return nil
	}
	out := make([]*core.Record, 0, len(records))
	for _, r := range records {
		if omniChatIsDesktop(r) || omniImplicit(r) || r.GetBool("closed") {
			continue
		}
		out = append(out, r)
	}
	return out
}

// omniAddressConflict turns an ambiguous match into the contract failure, with
// the candidates the human has to choose between.
func omniAddressConflict(app core.App, matches []*core.Record, now time.Time) *omniFailure {
	candidates := make([]map[string]any, 0, len(matches))
	for _, r := range matches {
		owner := r.GetString("owner_name")
		if user, err := app.FindRecordById("users", r.GetString("owner")); err == nil {
			if handle := omniChatHandleOf(app, user); handle != "" {
				owner = handle
			}
		}
		candidates = append(candidates, map[string]any{"session_id": r.GetString("session_id"),
			"label": r.GetString("label"), "owner": owner, "status": omniSessionStatus(r, now)})
	}
	f := omniFail("conflict")
	f.Detail = map[string]any{"candidates": candidates}
	return f
}

// omniSessionStatus is the presence as clients read it: working (in use), idle
// (open and waiting) and closed (gone, still listed for an hour).
func omniSessionStatus(r *core.Record, now time.Time) string {
	if r.GetBool("closed") {
		return "closed"
	}
	switch omniAgentStatus(r, now) {
	case "active":
		return "working"
	case "idle":
		return "idle"
	}
	return "closed"
}

// omniResolve maps one address string to its destination.
func omniResolve(s omniScope, address string) (*omniTarget, *omniFailure) {
	address = strings.TrimSpace(address)
	if address == "" {
		return nil, omniFail("invalid_request")
	}
	now := time.Now()
	switch {
	case strings.HasPrefix(address, "#"):
		channel := strings.ToLower(strings.TrimPrefix(address, "#"))
		if channel != Tenant(s.app) {
			return nil, omniLookupMiss(s.app, "group", address) // the group channel is the only one
		}
		return &omniTarget{kind: "channel", channel: Tenant(s.app)}, nil
	case strings.HasPrefix(address, "@"):
		user, f := omniChatUserByHandle(s.app, address)
		if f != nil {
			return nil, f
		}
		return &omniTarget{kind: "person", user: user}, nil
	case omniActorAddress.MatchString(address):
		user, err := s.app.FindRecordById("users", strings.TrimPrefix(address, "actor:pb:"))
		if err != nil {
			return nil, omniLookupMiss(s.app, "actor", address)
		}
		if _, f := omniCurrentUser(s.app, user.Id); f != nil {
			return nil, omniLookupMiss(s.app, "actor", address)
		}
		return &omniTarget{kind: "person", user: user}, nil
	case omniDeviceAddress.MatchString(address):
		id := strings.TrimPrefix(address, "device:")
		device, err := s.app.FindRecordById("mm_devices", id)
		if err != nil || omniDeviceStatus(device) != "active" {
			return nil, omniLookupMiss(s.app, "device", address)
		}
		return &omniTarget{kind: "device", deviceID: id}, nil
	case omniUUID.MatchString(strings.ToLower(address)):
		// A full id is explicit: it reaches the session whatever its presence is.
		agent, err := sessionFind(s.app, strings.ToLower(address))
		// mcp rows are no address, except a personal session identity for
		// its own owner (a reply from another of the owner's sessions).
		if err != nil || agent.GetBool("hidden") || omniImplicit(agent) && !(omniPersonalSessionRow(agent) && agent.GetString("owner") == s.user.Id) {
			return nil, omniLookupMiss(s.app, "session", address)
		}
		return &omniTarget{kind: "session", agent: agent}, nil
	}
	matches := omniAddressCandidates(s.app, now)
	compact := strings.ToLower(strings.ReplaceAll(address, "-", ""))
	if omniHexPrefix.MatchString(compact) {
		matches = slices.DeleteFunc(matches, func(r *core.Record) bool {
			return !strings.HasPrefix(strings.ReplaceAll(r.GetString("session_id"), "-", ""), compact)
		})
	} else {
		matches = slices.DeleteFunc(matches, func(r *core.Record) bool { return !strings.EqualFold(strings.TrimSpace(r.GetString("label")), address) })
	}
	switch len(matches) {
	case 0:
		return nil, omniLookupMiss(s.app, "session", address)
	case 1:
		return &omniTarget{kind: "session", agent: matches[0]}, nil
	}
	return nil, omniAddressConflict(s.app, matches, now)
}

// Only a known, addressable closed session can fall back. An unknown or
// hidden UUID remains a lookup miss and cannot reveal its owner.
func omniClosedSessionOwner(s omniScope, session string) (string, *omniFailure) {
	a, err := sessionFind(s.app, session)
	if err != nil {
		return "", omniLookupMiss(s.app, "session", session)
	}
	if !a.GetBool("closed") {
		return "", nil
	}
	owner := a.GetString("owner")
	if _, f := omniCurrentUser(s.app, owner); f != nil {
		return "", f
	}
	return owner, nil
}

// omniResolveToRead also finds a person who left the company: nobody can write
// to them any more, but what they and the caller wrote to each other stays.
func omniResolveToRead(s omniScope, address string) (*omniTarget, *omniFailure) {
	target, miss := omniResolve(s, address)
	if miss == nil || miss.Code != "not_found" || !strings.HasPrefix(strings.TrimSpace(address), "@") {
		return target, miss
	}
	handle := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(address), "@"))
	users := omniChatDirectoryUsers(s.app)
	for id, h := range omniChatHandleIndex(s.app, users) {
		if h != handle || id == s.user.Id {
			continue
		}
		var talked bool
		err := s.app.DB().NewQuery("SELECT EXISTS (SELECT 1 FROM items WHERE place = {:dm})").Bind(dbx.Params{"dm": omniChatDM(s.user.Id, id)}).Row(&talked)
		if err != nil || !talked {
			break // somebody the caller never talked to stays unknown
		}
		user, err := s.app.FindRecordById("users", id)
		if err != nil {
			break
		}
		return &omniTarget{kind: "person", user: user}, nil
	}
	return nil, miss
}
