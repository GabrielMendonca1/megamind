package megamind

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const personFeaturesHeader = "group_post,people_presence,space_branch_agents,person_requests,dm_asks,one_step_reply"

// These endpoints never resolve a caller session, even implicitly.
func personRoute(fn func(*core.RequestEvent, omniScope) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		e.Response.Header().Set("Megamind-Person-API", "1")
		features := personFeaturesHeader
		if spaceSessionsEnabled(e.App) {
			features += "," + spaceSessionsFeature
		}
		e.Response.Header().Set("Megamind-Person-Features", features)
		user, device, f := omniDeviceUser(e)
		if f != nil {
			return omniWriteError(e, f)
		}
		if e.Request.Method != "GET" && user.GetString("role") == "readonly" {
			return omniError(e, "forbidden")
		}
		return fn(e, omniScope{app: e.App, user: user, device: device})
	}
}

func registerPersonRoutes(g *router.RouterGroup[*core.RequestEvent]) {
	registerSpaceRoutes(g)
	g.GET("/people", personRoute(personPeople))
	g.GET("/work", personRoute(personWork))
	g.POST("/approvals/{id}", personRoute(personApprove))
	g.POST("/hive", personRoute(personHive))
	g.GET("/conversations", personRoute(personConversations))
	g.GET("/conversations/{with}/messages", personRoute(personMessages))
	g.POST("/messages", personRoute(personSend))
	g.POST("/requests", personRoute(personRequestCreate))
}

func personPeople(e *core.RequestEvent, s omniScope) error {
	now := time.Now()
	users := omniChatDirectoryUsers(s.app)
	handles := omniChatHandleIndex(e.App, users)
	sessionsByOwner := omniRecentSessionsByOwner(s.app, now)
	items := make([]map[string]any, 0, len(users))
	for _, u := range users {
		agents := []map[string]any{}
		shown, appOnline := omniShownSessions(sessionsByOwner[u.Id], s.user.Id, now)
		for _, a := range shown {
			state := omniSessionStatus(a, now)
			if state == "closed" {
				continue
			}
			agents = append(agents, personAgent(a, s.user.Id, a.GetString("project"), state))
		}
		items = append(items, map[string]any{
			"id":         u.Id,
			"name":       omniOwnerName(u),
			"handle":     handles[u.Id],
			"online":     len(agents) > 0 || appOnline,
			"app_online": appOnline,
			"agents":     agents,
		})
	}
	return e.JSON(200, map[string]any{"items": items})
}

// The people directory and Space member list expose the same agent fields.
func personAgent(a *core.Record, viewer, project, state string) map[string]any {
	return map[string]any{
		"session_id": a.GetString("session_id"),
		"project":    project,
		"branch":     a.GetString("branch"),
		"label":      a.GetString("label"),
		"note":       ownerText(a, viewer, "note"),
		"state":      state,
		"busy":       state == "working",
		"last_seen":  omniStamp(a.GetDateTime("last_seen").Time()),
	}
}

func personGroupTarget(app core.App, raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	ch := strings.ToLower(Tenant(app))
	return lower == ch || lower == "#"+ch || lower == "#geral" || lower == "#general"
}

// personAnswer writes what a person route answers.
func personAnswer(e *core.RequestEvent) func(map[string]any, *omniFailure) error {
	return func(out map[string]any, f *omniFailure) error {
		if f != nil {
			return omniWriteError(e, f)
		}
		return e.JSON(200, out)
	}
}

func personMessages(e *core.RequestEvent, s omniScope) error {
	return personAnswer(e)(personConversation(s, e.Request.PathValue("with"), e.Request.URL.Query().Get("since")))
}

// personConversation is the last page of a place, or what came after since.
func personConversation(s omniScope, with, since string) (map[string]any, *omniFailure) {
	channel := with
	if since != "" && !omniArgChatSince(since) {
		return nil, omniFail("invalid_request")
	}
	var items []map[string]any
	err := s.app.RunInTransaction(func(tx core.App) error {
		isDM := false
		switch {
		case strings.HasPrefix(with, "space:"):
			if _, f := joinedSpace(tx, strings.TrimPrefix(with, "space:"), s.user.Id); f != nil {
				return f
			}
		case omniChatDMPattern.MatchString(with):
			pair := strings.Split(with, ":")
			if (pair[1] != s.user.Id && pair[2] != s.user.Id) || with != omniChatDM(pair[1], pair[2]) {
				return omniFail("not_found")
			}
			isDM = true
		case personGroupTarget(s.app, with):
			channel = Tenant(s.app)
		default:
			var f *omniFailure
			channel, _, f = omniChatTarget(tx, s.user, strings.TrimPrefix(with, "@"), with, true)
			if f != nil || channel == Tenant(s.app) {
				return omniFail("not_found")
			}
			isDM = omniChatDMPattern.MatchString(channel)
		}
		var rows []*core.Record
		var f *omniFailure
		if isDM {
			// DM: the pair's posts and the asks between them, one page of items.
			a, b, _ := omniChatMembers(channel)
			params := dbx.Params{"c": channel, "u1": a, "u2": b}
			filter := "(place = {:c} || (kind = 'ask' && place = '' && ((from_person = {:u1} && to_person = {:u2}) || (from_person = {:u2} && to_person = {:u1}))))"
			filter += omniHiddenRoomsFilter(tx, s.user.Id, params)
			visible := dbx.NewExp(`(items.kind != 'ask' OR items.project = '' OR items.project NOT IN (
 SELECT key FROM mm_projects WHERE hidden = true OR (private_owner != '' AND private_owner != {:viewer})))`, dbx.Params{"viewer": s.user.Id})
			rows, f = omniFindPage(tx, filter, params, visible, since, omniChatReadDefault, false)
		} else {
			rows, f = omniReadChatRecords(tx, channel, since, omniChatReadDefault, s.user.Id)
		}
		if f != nil {
			return f
		}
		items = make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			data := itemData(r)
			item := map[string]any{"id": r.Id, "created_at": omniStamp(r.GetDateTime("created").Time()), "body": r.GetString("body"),
				"author_id": r.GetString("from_person"), "author_name": omniArgString(data, "author_name"),
				"author_kind": omniArgString(data, "author_kind"), "reply_to": r.GetString("reply_to")}
			items = append(items, outsideShown(item, r))
			if !isDM || r.GetString("kind") != itemAsk {
				continue
			}
			item["author_name"], item["author_kind"], item["reply_to"], item["kind"] = omniArgString(data, "from_name"), "agent", "", "ask"
			if data["browser_origin"] == true {
				item["author_kind"] = "human"
			}
			ask := map[string]any{"id": r.Id, "title": r.GetString("title"), "status": askWireState(r.GetString("state")),
				"project_id": r.GetString("project"), "result": itemResult(r)}
			if spaceID := omniArgString(data, "space_id"); spaceID != "" {
				ask["space_id"] = spaceID
			}
			item["ask"] = ask
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return map[string]any{"channel": channel, "items": items}, nil
}

func personSend(e *core.RequestEvent, s omniScope) error {
	var in struct {
		To        string `json:"to"`
		Body      string `json:"body"`
		Reply     string `json:"reply_to"`
		RequestID string `json:"request_id"`
	}
	if omniDecode(e, &in) != nil || !omniArgBody(in.Body) ||
		(in.Reply != "" && !omniRecordID.MatchString(in.Reply)) || (in.RequestID != "" && !omniArgUUID(in.RequestID)) {
		return omniError(e, "invalid_request")
	}
	if f := omniSecretScan(in.Body, nil); f != nil {
		return omniWriteError(e, f)
	}
	var to string
	author := omniChatAuthor{user: s.user, device: s.device, kind: "human"}
	switch {
	case personGroupTarget(e.App, in.To):
		to = Tenant(e.App)
	case strings.HasPrefix(in.To, "space:"):
		id := strings.TrimPrefix(in.To, "space:")
		if !omniRecordID.MatchString(id) {
			return omniError(e, "invalid_request")
		}
		author.space = id
	case strings.HasPrefix(in.To, "@"):
		handle := strings.TrimPrefix(in.To, "@")
		if !omniChatHandlePattern.MatchString(handle) || omniChatHandleReserved(e.App, handle) {
			return omniError(e, "invalid_request")
		}
		to = handle
	default:
		return omniError(e, "invalid_request")
	}
	result, f := omniChatPostFiles(e, author, to, in.To, in.Body, in.RequestID, in.Reply, "", nil)
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(200, map[string]any{"message_id": result["message_id"], "channel": result["channel"]})
}

func personRequestCreate(e *core.RequestEvent, s omniScope) error {
	var in struct {
		To        string `json:"to"`
		ProjectID string `json:"project_id"`
		SpaceID   string `json:"space_id"`
		Title     string `json:"title"`
		Body      string `json:"body"`
		TTLHours  int    `json:"ttl_hours"`
		RequestID string `json:"request_id"`
	}
	if omniDecode(e, &in) != nil || !strings.HasPrefix(in.To, "@") || !omniArgTitle(in.Title) || !omniArgBody(in.Body) ||
		(in.ProjectID != "" && !omniArgID(in.ProjectID)) ||
		(in.SpaceID != "" && !omniRecordID.MatchString(in.SpaceID)) ||
		(in.TTLHours < 0 || in.TTLHours > 168) ||
		(in.RequestID != "" && !omniArgUUID(in.RequestID)) {
		return omniError(e, "invalid_request")
	}
	handle := strings.TrimPrefix(in.To, "@")
	if !omniChatHandlePattern.MatchString(handle) || omniChatHandleReserved(e.App, handle) {
		return omniError(e, "invalid_request")
	}
	if f := omniSecretScan([]any{in.Title, in.Body}, nil); f != nil {
		return omniWriteError(e, f)
	}
	requestID := in.RequestID
	if requestID == "" {
		requestID = uuid.NewString()
	}
	// A fixed origin per user keeps the idempotency key theirs without a live session.
	originSession := uuid.NewSHA1(uuid.NameSpaceURL, []byte("megamind:"+Tenant(e.App)+":person:"+s.user.Id)).String()
	var item map[string]any
	err := s.app.RunInTransaction(func(tx core.App) error {
		if f := checkDeviceWrite(tx, s.user, s.device); f != nil {
			return f
		}
		txScope := omniScope{app: tx, user: s.user, device: s.device}
		if in.RequestID != "" {
			if r := itemReplay(txScope, originSession, requestID, itemAsk); r != nil {
				item = omniUserRequestItem(tx, r, s.user.Id)
				item["replayed"] = true
				return nil
			}
		}
		target, f := omniResolve(txScope, in.To)
		if f != nil {
			return f
		}
		if target.kind != "person" || target.user == nil {
			return omniFail("invalid_request")
		}
		project := in.ProjectID
		if in.SpaceID != "" {
			sp, f := joinedSpace(tx, in.SpaceID, s.user.Id)
			if f != nil {
				return f
			}
			projRec, err := tx.FindRecordById("mm_projects", sp.GetString("project"))
			if err != nil {
				return omniFail("upstream_unavailable")
			}
			spaceProj := projRec.GetString("key")
			if project == "" {
				project = spaceProj
			} else if project != spaceProj {
				return omniFail("invalid_request")
			}
		}
		if project != "" {
			_, err := tx.FindFirstRecordByFilter("mm_projects", "key = {:k} && hidden = false && (private_owner = '' || private_owner = {:u})", dbx.Params{"k": project, "u": s.user.Id})
			if errors.Is(err, sql.ErrNoRows) {
				return omniFail("not_found")
			}
			if err != nil {
				return err
			}
		}
		var recent int
		if err := tx.DB().NewQuery("SELECT count(*) FROM items WHERE kind = 'ask' AND from_person = {:u} AND created > {:from}").
			Bind(dbx.Params{"u": s.user.Id, "from": omniDate(time.Now().Add(-time.Minute))}).Row(&recent); err != nil {
			return err
		}
		if recent >= omniChatPostsPerMin {
			return omniFail("rate_limited")
		}
		r, err := itemNew(tx, itemAsk)
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		r.Set("from_session", originSession)
		r.Set("from_device", s.device.Id)
		r.Set("from_person", s.user.Id)
		r.Set("via", omniSenderVia(s.device))
		itemSetAddress(r, "actor", target.user.Id, target.user.Id)
		r.Set("project", project)
		r.Set("title", in.Title)
		r.Set("body", in.Body)
		r.Set("client_id", itemClient(originSession, requestID))
		itemSetData(r, "from_name", omniOwnerName(s.user), "browser_origin", true, "space_id", in.SpaceID)
		if f := askSave(tx, r, in.TTLHours); f != nil {
			return f
		}
		item = omniUserRequestItem(tx, r, s.user.Id)
		return nil
	})
	if err != nil {
		return omniDBError(e, err)
	}
	return e.JSON(200, item)
}
