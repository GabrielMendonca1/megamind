package megamind

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
	"github.com/pocketbase/pocketbase/tools/types"
)

const visibleSpace = "project.hidden = false && project.private_owner = ''"

func spaceRecord(app core.App, id string) (*core.Record, *omniFailure) {
	r, err := app.FindFirstRecordByFilter("mm_spaces", visibleSpace+" && id = {:id}", dbx.Params{"id": id})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, omniFail("not_found")
	}
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return r, nil
}
func joinedSpace(app core.App, id, user string) (*core.Record, *omniFailure) {
	r, f := spaceRecord(app, id)
	if f == nil && !slices.Contains(r.GetStringSlice("members"), user) {
		return nil, omniFail("forbidden")
	}
	return r, f
}
func personConversations(e *core.RequestEvent, s omniScope) error {
	if s.guestPass != nil {
		return personGuestConversations(e, s)
	}
	// Resolve membership and read the previews at the same point in time.
	var items []map[string]any
	err := s.app.RunInTransaction(func(tx core.App) error {
		rows, err := tx.FindRecordsByFilter("mm_spaces", visibleSpace, "", 0, 0)
		if err != nil {
			return err
		}
		extra := map[string]string{}
		for _, r := range rows {
			if slices.Contains(r.GetStringSlice("members"), s.user.Id) {
				extra["space:"+r.Id] = r.GetString("name")
			}
		}
		items, err = chatChannels(tx, s.user, extra)
		return err
	})
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(200, map[string]any{"items": items})
}
func registerSpaceRoutes(g *router.RouterGroup[*core.RequestEvent]) {
	g.GET("/spaces", personRoute(spaceList))
	g.GET("/spaces/{id}", personRoute(spaceList))
	g.POST("/spaces", personRoute(spaceMutation("create")))
	g.POST("/spaces/{id}/join", personRoute(spaceMutation("join")))
	g.POST("/spaces/{id}/leave", personRoute(spaceMutation("leave")))
	g.PATCH("/spaces/{id}", personRoute(spaceMutation("rename")))
	g.DELETE("/spaces/{id}", personRoute(spaceMutation("delete")))
}
func spaceList(e *core.RequestEvent, s omniScope) error {
	filter, p := visibleSpace, dbx.Params{}
	id := e.Request.PathValue("id")
	if s.guestPass != nil {
		allowed := s.guestPass.GetString("space")
		if id != "" && id != allowed {
			return omniError(e, "forbidden")
		}
		filter += " && id = {:id}"
		p["id"] = allowed
	} else if id != "" {
		filter += " && id = {:id}"
		p["id"] = id
	}
	if project := e.Request.URL.Query().Get("project"); project != "" {
		filter += " && project.key = {:p}"
		p["p"] = project
	}
	rows, err := s.app.FindRecordsByFilter("mm_spaces", filter, "created,id", 0, 0, p)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	if s.guestPass != nil && len(rows) == 0 {
		return spacePassWriteExpired(e)
	}
	if id != "" && len(rows) == 0 {
		return omniError(e, "not_found")
	}
	now := time.Now()
	if errs := s.app.ExpandRecords(rows, []string{"project"}, nil); len(errs) != 0 {
		return omniError(e, "upstream_unavailable")
	}
	// Project activity must not disappear just because the member has many
	// more recent sessions in unrelated projects.
	live, err := s.app.FindRecordsByFilter("mm_agents", "closed = false && hidden = false && harness != 'mcp' && last_seen >= {:since}", "-last_seen,id", 0, 0, dbx.Params{"since": omniDate(now.Add(-omniIdleWindow))})
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	type ownerProject struct{ owner, project string }
	agents := map[ownerProject][]*core.Record{}
	// With Space sessions on, a member's agents are only the sessions
	// explicitly linked to this Space (mm_agents.space), never a guess from
	// project and branch. The key's second half is then the Space id.
	exact := spaceSessionsEnabled(e.App)
	for _, a := range live {
		if !omniChatIsDesktop(a) && omniSessionStatus(a, now) != "closed" {
			k := ownerProject{a.GetString("owner"), a.GetString("project")}
			if exact {
				k.project = a.GetString("space")
			}
			agents[k] = append(agents[k], a)
		}
	}
	handles := omniChatHandleIndex(e.App, omniChatDirectoryUsers(s.app))
	lastActive, err := spaceLastActive(s.app, rows)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	items := []map[string]any{}
	for _, r := range rows {
		project := r.ExpandedOne("project")
		if project == nil {
			return omniError(e, "upstream_unavailable")
		}
		key := project.GetString("key")
		spaceBranch := r.GetString("branch")
		ownerID := r.GetString("owner")
		members := []map[string]any{}
		// With Space sessions on, a session note is shown only to members.
		hideNote := exact && (s.user == nil || s.guestPass != nil || !spaceMember(r, s.user.Id))
		for _, u := range r.GetStringSlice("members") {
			sessions := []map[string]any{}
			match := ownerProject{u, key}
			if exact {
				match.project = r.Id
			}
			for _, a := range agents[match] {
				branch := a.GetString("branch")
				if !exact && branch != "" && spaceBranch != "" && branch != spaceBranch {
					continue
				}
				state := omniSessionStatus(a, now)
				note := a.GetString("note")
				if hideNote {
					note = ""
				}
				sessions = append(sessions, map[string]any{
					"session_id": a.GetString("session_id"),
					"project":    key,
					"branch":     branch,
					"label":      a.GetString("label"),
					"note":       note,
					"state":      state,
					"busy":       state == "working",
					"last_seen":  omniStamp(a.GetDateTime("last_seen").Time()),
				})
			}
			role := "member"
			if u == ownerID {
				role = "owner"
			}
			members = append(members, map[string]any{"id": u, "handle": handles[u], "role": role, "agents": sessions})
		}
		for _, g := range personActiveSpaceGuests(s.app, r.Id, now) {
			members = append(members, map[string]any{
				"id":         "guest:" + g.Id,
				"handle":     g.GetString("guest_handle"),
				"name":       g.GetString("guest_name"),
				"role":       "guest",
				"expires_at": omniStamp(g.GetDateTime("expires_at").Time()),
				"agents":     []map[string]any{},
			})
		}
		items = append(items, map[string]any{"id": r.Id, "company": Tenant(e.App), "name": r.GetString("name"), "project_id": key, "branch": spaceBranch, "owner": ownerID, "visibility": "shared", "created_at": omniStamp(r.GetDateTime("created").Time()), "last_active_at": omniStamp(lastActive[r.Id]), "members": members})
	}
	if id != "" {
		// Members (never guests) also see each linked session's goal and tasks.
		if exact && s.guestPass == nil && s.user != nil && spaceMember(rows[0], s.user.Id) {
			sessions, err := spaceSessionItems(s.app, rows[0], now)
			if err != nil {
				return omniError(e, "upstream_unavailable")
			}
			items[0]["sessions"] = sessions
		}
		return e.JSON(200, items[0])
	}
	return e.JSON(200, map[string]any{"items": items})
}

// The latest sign that a Space is used: its creation, a message in its
// conversation, or a session linked to it (closed ones too). Clients use it to
// suggest archiving a Space nobody uses; it says nothing about who or what.
func spaceLastActive(app core.App, rows []*core.Record) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	if len(rows) == 0 {
		return out, nil
	}
	ids, channels := []any{}, []any{}
	for _, r := range rows {
		out[r.Id] = r.GetDateTime("created").Time()
		ids = append(ids, r.Id)
		channels = append(channels, "space:"+r.Id)
	}
	type stamp struct {
		Key string `db:"k"`
		At  string `db:"at"`
	}
	var messages, sessions []stamp
	if err := app.DB().Select("place AS k", "MAX(created) AS at").From(omniItems).
		Where(dbx.In("place", channels...)).GroupBy("place").All(&messages); err != nil {
		return nil, err
	}
	if err := app.DB().Select("space AS k", "MAX(last_seen) AS at").From("mm_agents").
		Where(dbx.In("space", ids...)).GroupBy("space").All(&sessions); err != nil {
		return nil, err
	}
	later := func(id, at string) {
		if t, err := types.ParseDateTime(at); err == nil && t.Time().After(out[id]) {
			out[id] = t.Time()
		}
	}
	for _, m := range messages {
		later(strings.TrimPrefix(m.Key, "space:"), m.At)
	}
	for _, a := range sessions {
		later(a.Key, a.At)
	}
	return out, nil
}

func spaceMutation(action string) func(*core.RequestEvent, omniScope) error {
	return spaceMutationForSession(action, "")
}

// MCP may also link a live session. Either both the membership and the
// session link commit, or neither does. REST joins remain person-only.
func spaceMutationForSession(action, sessionID string) func(*core.RequestEvent, omniScope) error {
	return func(e *core.RequestEvent, s omniScope) error {
		if s.guestPass != nil {
			return omniError(e, "forbidden")
		}
		var in struct{ Project, Name, Branch string }
		if action == "create" && (omniDecode(e, &in) != nil || strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Branch) == "" || len(in.Name) > 100 || len(in.Branch) > 255 || !omniNoNUL(in.Name+in.Branch)) {
			return omniError(e, "invalid_request")
		}
		if action == "rename" && (omniDecode(e, &in) != nil || strings.TrimSpace(in.Name) == "" || len(in.Name) > 100 || !omniNoNUL(in.Name) || strings.ContainsAny(in.Name, "\r\n")) {
			return omniError(e, "invalid_request")
		}
		id := e.Request.PathValue("id")
		err := s.app.RunInTransaction(func(tx core.App) error {
			if f := checkDeviceWrite(tx, s.user, s.device); f != nil {
				return f
			}
			if action == "create" {
				project, err := tx.FindFirstRecordByFilter("mm_projects", "key = {:key} && hidden = false && private_owner = ''", dbx.Params{"key": in.Project})
				if errors.Is(err, sql.ErrNoRows) {
					return omniFail("not_found")
				}
				if err != nil {
					return err
				}
				col, err := tx.FindCollectionByNameOrId("mm_spaces")
				if err != nil {
					return err
				}
				r := core.NewRecord(col)
				r.Set("project", project.Id)
				r.Set("owner", s.user.Id)
				r.Set("members", []string{s.user.Id})
				r.Set("name", in.Name)
				r.Set("branch", in.Branch)
				err = tx.Save(r)
				id = r.Id
				return err
			}
			r, f := spaceRecord(tx, id)
			if f != nil {
				return f
			}
			members := r.GetStringSlice("members")
			switch action {
			case "delete":
				if r.GetString("owner") != s.user.Id {
					return omniFail("forbidden")
				}
				// The Space's posts go with it.
				if err := itemsDeletePlace(tx, "space:"+r.Id); err != nil {
					return err
				}
				return tx.Delete(r)
			case "rename":
				if r.GetString("owner") != s.user.Id {
					return omniFail("forbidden")
				}
				r.Set("name", strings.TrimSpace(in.Name))
				return tx.Save(r)
			case "join":
				if !slices.Contains(members, s.user.Id) {
					r.Set("members", append(members, s.user.Id))
					if err := tx.Save(r); err != nil {
						return err
					}
				}
				if sessionID == "" {
					return nil
				}
				s.app = tx
				agent, f := spaceOperatorTarget(s, sessionID)
				if f != nil {
					return f
				}
				agent.Set("space_detached", false)
				if _, _, f := spaceLinkHello(s, agent, map[string]any{"space_id": id, "project_id": agent.GetString("project")}); f != nil {
					return f
				}
				if agent.GetString("space") == id {
					return nil
				}
				agent.Set("space", id)
				return tx.Save(agent)
			case "leave":
				if sessionID != "" {
					s.app = tx
					agent, f := spaceOperatorTarget(s, sessionID)
					if f != nil {
						return f
					}
					if agent.GetString("space") != id {
						return nil
					}
					agent.Set("space", "")
					agent.Set("space_detached", true)
					agent.Set("work", nil)
					return tx.Save(agent)
				}
				if r.GetString("owner") == s.user.Id {
					return &omniFailure{Code: "conflict", Message: "The owner cannot leave this Space. Keep it or use space_delete to delete it and its conversation."}
				}
				if !slices.Contains(members, s.user.Id) {
					return nil
				}
				members = slices.DeleteFunc(members, func(m string) bool { return m == s.user.Id })
				// A member who leaves no longer publishes work into this Space.
				if _, err := tx.DB().NewQuery("UPDATE mm_agents SET work = NULL WHERE space = {:space} AND owner = {:owner}").Bind(dbx.Params{"space": r.Id, "owner": s.user.Id}).Execute(); err != nil {
					return err
				}
			}
			r.Set("members", members)
			return tx.Save(r)
		})
		if err != nil {
			return companyWriteFailure(e, err)
		}
		return e.JSON(200, map[string]string{"id": id})
	}
}
