package megamind

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// Area claims (plan §8b): a task reserves repo-relative areas of a project.
//   - "server/" or "server" — a directory prefix; "server/api.go" — a file;
//   - "web/**/*.ts" — a glob (* within a segment, ** across segments, ?);
//   - "server/api.go#Handler" — one symbol of a file.
// Overlap is prefix and glob aware; a path claim overlaps every symbol claim
// inside it. An exclusive claim refuses any overlapping claim; shared claims
// coexist and every holder is told about the others. A claim is live while
// its session heartbeats and becomes stale 10 minutes after the last one.

const omniClaimStaleAfter = 10 * time.Minute
const omniClaimsPerCall = 20

func omniValidAreas(v any) bool {
	list, ok := v.([]any)
	if !ok || len(list) == 0 || len(list) > omniClaimsPerCall {
		return false
	}
	for _, item := range list {
		s, ok := item.(string)
		if !ok || omniNormArea(s) == "" {
			return false
		}
	}
	return true
}

// omniNormArea cleans one area or returns "" when it is not repo-relative.
func omniNormArea(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "./")
	if s == "" || len(s) > 400 || strings.HasPrefix(s, "/") || strings.Contains(s, "..") || omniWindowsAbsolute(s) || strings.Count(s, "#") > 1 {
		return ""
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return ""
		}
	}
	if strings.HasPrefix(s, "#") {
		return ""
	}
	return s
}

func omniAreaKind(area string) string {
	switch {
	case strings.Contains(area, "#"):
		return "symbol"
	case strings.ContainsAny(area, "*?"):
		return "glob"
	}
	return "path"
}

func omniGlobRegexp(glob string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(glob); i++ {
		c := glob[i]
		switch {
		case c == '*' && i+1 < len(glob) && glob[i+1] == '*':
			b.WriteString(".*")
			i++
			if i+1 < len(glob) && glob[i+1] == '/' {
				i++
				b.WriteString("/?")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("(/.*)?$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return regexp.MustCompile("^$")
	}
	return re
}

// omniGlobStem is the literal directory prefix of a glob.
func omniGlobStem(glob string) string {
	i := strings.IndexAny(glob, "*?")
	if i < 0 {
		return glob
	}
	stem := glob[:i]
	if j := strings.LastIndex(stem, "/"); j >= 0 {
		return stem[:j+1]
	}
	return ""
}

// omniUnder reports whether path is dir itself or inside it.
func omniUnder(path, dir string) bool {
	dir = strings.TrimSuffix(dir, "/")
	return dir == "" || path == dir || strings.HasPrefix(path, dir+"/")
}

func omniPathsOverlap(a, b string) bool {
	ga, gb := strings.ContainsAny(a, "*?"), strings.ContainsAny(b, "*?")
	switch {
	case !ga && !gb:
		return omniUnder(a, b) || omniUnder(b, a)
	case ga && !gb:
		return omniGlobOverlapsPath(a, b)
	case !ga && gb:
		return omniGlobOverlapsPath(b, a)
	}
	// Two globs: conservative. Their stems must nest, and two different
	// literal suffixes ("*.go" vs "*.ts") never meet.
	sa, sb := omniGlobStem(a), omniGlobStem(b)
	if !(omniUnder(sa, sb) || omniUnder(sb, sa)) {
		return false
	}
	return omniGlobSuffix(a) == "" || omniGlobSuffix(b) == "" || strings.HasSuffix(omniGlobSuffix(a), omniGlobSuffix(b)) || strings.HasSuffix(omniGlobSuffix(b), omniGlobSuffix(a))
}

func omniGlobSuffix(glob string) string {
	i := strings.LastIndexAny(glob, "*?/")
	if i < 0 || glob[i] == '/' {
		return ""
	}
	return glob[i+1:]
}

// A glob overlaps a literal path when it matches the path (or something
// inside it, for a directory), or the path is a directory above its stem.
func omniGlobOverlapsPath(glob, path string) bool {
	if omniGlobRegexp(glob).MatchString(strings.TrimSuffix(path, "/")) {
		return true
	}
	stem := omniGlobStem(glob)
	if omniUnder(stem, path) {
		return true // path is a directory containing the glob's stem
	}
	if omniUnder(path, stem) && strings.HasSuffix(path, "/") {
		// A directory inside the stem: the glob may reach files in it.
		return omniGlobSuffix(glob) == "" || strings.Contains(glob, "**")
	}
	return false
}

// omniAreasOverlap applies the path rule and the symbol rule.
func omniAreasOverlap(a, b string) bool {
	pa, sa, hasA := strings.Cut(a, "#")
	pb, sb, hasB := strings.Cut(b, "#")
	if hasA && hasB {
		return pa == pb && sa == sb
	}
	return omniPathsOverlap(pa, pb)
}

type omniClaimRow struct {
	record *core.Record
	stale  bool
	agent  *core.Record
}

// omniLiveClaims loads the unreleased claims matching filter and marks the
// ones whose session stopped heartbeating (or closed) as stale.
func omniLiveClaims(app core.App, filter string, params dbx.Params, now time.Time) ([]omniClaimRow, error) {
	rs, err := app.FindRecordsByFilter("mm_claims", "state = 'live' && ("+filter+")", "created_at", 500, 0, params)
	if err != nil {
		return nil, err
	}
	out := make([]omniClaimRow, 0, len(rs))
	cache := map[string]*core.Record{}
	for _, r := range rs {
		session := r.GetString("session")
		agent, ok := cache[session]
		if !ok {
			agent, _ = app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
			cache[session] = agent
		}
		stale := agent == nil || agent.GetBool("closed") || now.Sub(agent.GetDateTime("last_seen").Time()) > omniClaimStaleAfter
		out = append(out, omniClaimRow{r, stale, agent})
	}
	return out, nil
}

func omniClaimItem(app core.App, row omniClaimRow, now time.Time, viewer string) map[string]any {
	r := row.record
	state := "live"
	if row.stale {
		state = "stale"
	}
	by := "@" + omniHandleOrName(app, r.GetString("owner"), r.GetString("owner_name"))
	if label := r.GetString("label"); label != "" {
		by += " / " + label
	}
	if omniPersonalSessionRow(row.agent) && viewer != "" && viewer == r.GetString("owner") && row.agent.GetString("cwd") != "" {
		by += " · " + row.agent.GetString("cwd") // the folder is the owner's to see
	}
	item := map[string]any{"id": r.Id, "area": r.GetString("area"), "mode": r.GetString("mode"), "by": by,
		"session": omniRef(r.GetString("session")), "state": state, "since": omniV8Ago(r.GetDateTime("created_at").Time(), now)}
	if task := r.GetString("task"); task != "" {
		item["task"] = task
	}
	if row.agent != nil {
		item["heartbeat"] = omniV8Ago(row.agent.GetDateTime("last_seen").Time(), now)
	}
	return item
}

func omniHandleOrName(app core.App, owner, fallback string) string {
	if u, err := app.FindRecordById("users", owner); err == nil {
		if h := omniChatHandleOf(app, u); h != "" {
			return h
		}
		return omniOwnerName(u)
	}
	return fallback
}

// omniClaimsOf lists the unreleased claims matching one field.
func omniClaimsOf(app core.App, filter string, value string, now time.Time, viewer string) []map[string]any {
	rows, err := omniLiveClaims(app, filter, dbx.Params{"v": value}, now)
	if err != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, omniClaimItem(app, row, now, viewer))
	}
	return out
}

// omniClaimOverlaps lists overlapping pairs among claim items of different
// sessions (status scope=project).
func omniClaimOverlaps(claims []map[string]any) []map[string]any {
	out := []map[string]any{}
	for i := 0; i < len(claims); i++ {
		for j := i + 1; j < len(claims); j++ {
			a, b := claims[i], claims[j]
			if a["session"] == b["session"] || !omniAreasOverlap(fmt.Sprint(a["area"]), fmt.Sprint(b["area"])) {
				continue
			}
			out = append(out, map[string]any{"a": fmt.Sprintf("%s %s", a["by"], a["area"]), "b": fmt.Sprintf("%s %s", b["by"], b["area"])})
		}
	}
	return out
}

// omniClaim records claims for the caller's session after checking every
// live claim of the project in the same transaction. It returns the created
// claims and the overlaps with shared holders; an exclusive conflict refuses
// the whole call with area_claimed and notifies the holder.
func omniClaim(s omniScope, agent *core.Record, project, repo, task, mode string, areas []string, takeover bool) (map[string]any, *omniFailure) {
	now := time.Now()
	session := agent.GetString("session_id")
	var created []*core.Record
	type hit struct {
		mine, theirs string
		row          omniClaimRow
	}
	var hits []hit
	var notify []omniClaimRow
	var refused *omniFailure
	err := s.app.RunInTransaction(func(tx core.App) error {
		rows, err := omniLiveClaims(tx, "project = {:p}", dbx.Params{"p": project}, now)
		if err != nil {
			return err
		}
		hits = nil
		var stale []omniClaimRow
		for _, area := range areas {
			for _, row := range rows {
				r := row.record
				if r.GetString("session") == session || !omniAreasOverlap(area, r.GetString("area")) {
					continue
				}
				if repo != "" && r.GetString("repo_key") != "" && r.GetString("repo_key") != repo {
					continue
				}
				if row.stale {
					stale = append(stale, row)
					continue
				}
				hits = append(hits, hit{area, r.GetString("area"), row})
			}
		}
		if len(stale) > 0 && !takeover {
			items := []string{}
			for _, row := range stale {
				items = append(items, fmt.Sprintf("%s (%s, last heartbeat %s)", row.record.GetString("area"), omniClaimItem(tx, row, now, s.user.Id)["by"], omniV8Ago(omniHeartbeat(row), now)))
			}
			f := omniFailHint("claim_stale", "These claims are stale (no heartbeat for 10 minutes). Retry with takeover: true to take them over.")
			f.Field, f.Candidates = "areas", items
			refused = f
			return nil
		}
		for _, h := range hits {
			if mode == "exclusive" || h.row.record.GetString("mode") == "exclusive" {
				items := []string{}
				for _, x := range hits {
					items = append(items, fmt.Sprintf("%s held by %s (%s, task %s, heartbeat %s)", x.theirs, omniClaimItem(tx, x.row, now, s.user.Id)["by"], x.row.record.GetString("mode"), omniOr(x.row.record.GetString("task"), "-"), omniV8Ago(omniHeartbeat(x.row), now)))
				}
				f := omniFailHint("area_claimed", "Pick areas outside these claims, claim mode shared, or ask the holder (send to their session) to release.")
				f.Field, f.Candidates = "areas", items
				refused = f
				return nil
			}
		}
		for _, row := range stale {
			row.record.Set("state", "taken_over")
			row.record.Set("released_at", now)
			if err := tx.Save(row.record); err != nil {
				return err
			}
		}
		col, err := tx.FindCollectionByNameOrId("mm_claims")
		if err != nil {
			return err
		}
		created = nil
		for _, area := range areas {
			r := core.NewRecord(col)
			r.Set("project", project)
			r.Set("repo_key", repo)
			r.Set("task", task)
			r.Set("session", session)
			r.Set("owner", s.user.Id)
			r.Set("owner_name", omniOwnerName(s.user))
			r.Set("label", agent.GetString("label"))
			r.Set("area_kind", omniAreaKind(area))
			r.Set("area", area)
			r.Set("mode", mode)
			r.Set("state", "live")
			r.Set("created_at", now)
			if err := tx.Save(r); err != nil {
				return err
			}
			created = append(created, r)
		}
		text := fmt.Sprintf("%s claims %s (%s)", omniOr(task, "work"), strings.Join(areas, ", "), mode)
		if len(stale) > 0 {
			text += fmt.Sprintf("; took over %d stale claim(s)", len(stale))
		}
		_, f := omniBoardWrite(tx, s, project, task, "claim", text, session, "hub")
		if f != nil {
			return f
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	// Both sides learn of an overlap: the caller in this answer (or the
	// refusal), the holder through an inbox notice and an overlap event.
	for _, h := range hits {
		notify = append(notify, h.row)
	}
	omniNotifyOverlap(s, agent, project, task, mode, areas, notify, refused != nil)
	if refused != nil {
		return nil, refused
	}
	claims := []map[string]any{}
	for _, r := range created {
		claims = append(claims, omniClaimItem(s.app, omniClaimRow{r, false, agent}, now, s.user.Id))
	}
	overlaps := []map[string]any{}
	for _, h := range hits {
		overlaps = append(overlaps, map[string]any{"area": h.mine, "with": h.theirs, "by": omniClaimItem(s.app, h.row, now, s.user.Id)["by"], "session": omniRef(h.row.record.GetString("session")), "task": h.row.record.GetString("task")})
	}
	return map[string]any{"claims": claims, "overlaps": overlaps}, nil
}

func omniHeartbeat(row omniClaimRow) time.Time {
	if row.agent == nil {
		return time.Time{}
	}
	return row.agent.GetDateTime("last_seen").Time()
}

func omniOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// omniNotifyOverlap tells each holder once per call: an inbox notice from the
// claiming session plus an `overlap` event to both sides' devices.
func omniNotifyOverlap(s omniScope, agent *core.Record, project, task, mode string, areas []string, holders []omniClaimRow, refused bool) {
	if len(holders) == 0 {
		return
	}
	if s.after != nil {
		// A refused claim rolls the call's transaction back; tell the holder
		// after it, with the base app.
		deferred := s
		deferred.after = nil
		*s.after = append(*s.after, func(app core.App) {
			deferred.app = app
			omniNotifyOverlap(deferred, agent, project, task, mode, areas, holders, refused)
		})
		return
	}
	now := time.Now()
	seen := map[string]bool{}
	devices := []string{s.device.Id}
	verb := "claimed"
	if refused {
		verb = "tried to claim (refused: your claim is exclusive or theirs was)"
	}
	for _, row := range holders {
		session := row.record.GetString("session")
		if seen[session] {
			continue
		}
		seen[session] = true
		body := fmt.Sprintf("[megamind] overlap in %s: @%s (session %s, task %s) %s %s (%s), overlapping your claim %s (task %s). Coordinate before editing; see status scope project.",
			project, omniHandleOrName(s.app, s.user.Id, omniOwnerName(s.user)), omniRef(agent.GetString("session_id")), omniOr(task, "-"), verb,
			strings.Join(areas, ", "), mode, row.record.GetString("area"), omniOr(row.record.GetString("task"), "-"))
		if err := omniNotice(s, agent, session, project, body, now); err != nil {
			s.app.Logger().Warn("overlap notice failed", "error", err)
		}
		if row.agent != nil {
			devices = append(devices, row.agent.GetString("device"))
		}
	}
	if bus := omniEventsBus; bus != nil {
		bus.publish(devices, omniEvent{"overlap", project})
	}
}

// omniNotice writes a hub notice into one session's inbox as a message from
// the acting session.
func omniNotice(s omniScope, from *core.Record, toSession, project, body string, now time.Time) error {
	col, err := s.app.FindCollectionByNameOrId("mm_messages")
	if err != nil {
		return err
	}
	m := core.NewRecord(col)
	m.Set("from_session", from.GetString("session_id"))
	m.Set("from_device", s.device.Id)
	m.Set("from_owner", s.user.Id)
	m.Set("from_via", omniSenderVia(s.device))
	m.Set("from_owner_name", omniOwnerName(s.user))
	m.Set("from_label", from.GetString("label"))
	m.Set("to_kind", "session")
	m.Set("to_value", toSession)
	m.Set("project", project)
	m.Set("body", omniV8Trunc(body, omniMessageBodyLimit/2))
	m.Set("request_id", omniDerivedRequestID(s.device.Id, "notice:"+toSession, map[string]any{"body": body}, now))
	m.Set("expires_at", now.Add(omniMessageTTL))
	return s.app.Save(m)
}

// omniReleaseClaims releases the session's live claims (one task, or all).
func omniReleaseClaims(s omniScope, session, task string, now time.Time) int {
	filter, params := "session = {:s} && state = 'live'", dbx.Params{"s": session}
	if task != "" {
		filter += " && task = {:t}"
		params["t"] = task
	}
	rs, err := s.app.FindRecordsByFilter("mm_claims", filter, "", 500, 0, params)
	if err != nil {
		return 0
	}
	for _, r := range rs {
		r.Set("state", "released")
		r.Set("released_at", now)
		_ = s.app.Save(r)
	}
	return len(rs)
}

// omniAreaIntersect is the presence overlap of hello/register_agent, prefix
// and glob aware: the caller's paths that overlap any of the peer's.
func omniAreaIntersect(mine, theirs []string) []string {
	out := []string{}
	for _, a := range mine {
		for _, b := range theirs {
			if omniAreasOverlap(a, b) {
				out = append(out, a)
				break
			}
		}
	}
	return out
}
