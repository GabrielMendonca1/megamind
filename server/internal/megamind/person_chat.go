package megamind

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const personFeaturesHeader = "group_post,people_presence,space_branch_agents,person_requests,dm_asks,one_step_reply,space_pass"

// These endpoints never resolve a caller session, even implicitly.
func personRoute(fn func(*core.RequestEvent, omniScope) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		e.Response.Header().Set("Megamind-Person-API", "1")
		features := personFeaturesHeader
		if spaceSessionsEnabled(e.App) {
			features += "," + spaceSessionsFeature
		}
		e.Response.Header().Set("Megamind-Person-Features", features)
		if pass, handled, err := personSpacePassAuth(e); handled {
			return err
		} else if pass != nil {
			return fn(e, omniScope{app: e.App, guestPass: pass})
		}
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
	registerSpacePassRoutes(g)
	g.GET("/people", personRoute(personPeople))
	g.GET("/conversations", personRoute(personConversations))
	g.GET("/conversations/{with}/messages", personRoute(personMessages))
	g.POST("/messages", personRoute(personSend))
	g.POST("/requests", personRoute(personRequestCreate))
}

func personPeople(e *core.RequestEvent, s omniScope) error {
	if s.guestPass != nil {
		return personGuestPeople(e, s)
	}
	now := time.Now()
	users := omniChatDirectoryUsers(s.app)
	handles := omniChatHandleIndex(e.App, users)
	sessionsByOwner := omniRecentSessionsByOwner(s.app, now)
	items := make([]map[string]any, 0, len(users))
	for _, u := range users {
		online, appOnline := false, false
		agents := []map[string]any{}
		for _, a := range sessionsByOwner[u.Id] {
			if a.GetBool("hidden") && u.Id != s.user.Id {
				continue
			}
			last := a.GetDateTime("last_seen").Time()
			if omniChatIsDesktop(a) {
				if now.Sub(last) <= omniActiveWindow {
					appOnline = true
				}
				continue
			}
			if a.GetString("harness") == "mcp" {
				continue
			}
			state := omniSessionStatus(a, now)
			if state == "closed" {
				continue
			}
			if omniAgentStatus(a, now) != "recent" {
				online = true
			}
			agents = append(agents, map[string]any{
				"session_id": a.GetString("session_id"),
				"project":    a.GetString("project"),
				"branch":     a.GetString("branch"),
				"label":      a.GetString("label"),
				"note":       a.GetString("note"),
				"state":      state,
				"busy":       state == "working",
				"last_seen":  omniStamp(last),
			})
		}
		items = append(items, map[string]any{
			"id":         u.Id,
			"name":       omniOwnerName(u),
			"handle":     handles[u.Id],
			"online":     online || appOnline,
			"app_online": appOnline,
			"agents":     agents,
		})
	}
	return e.JSON(200, map[string]any{"items": items})
}

func personGroupTarget(app core.App, raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	ch := strings.ToLower(Tenant(app))
	return lower == ch || lower == "#"+ch || lower == "#geral" || lower == "#general"
}

func personMessages(e *core.RequestEvent, s omniScope) error {
	with := e.Request.PathValue("with")
	channel := with
	since := e.Request.URL.Query().Get("since")
	if since != "" && !omniArgChatSince(since) {
		return omniError(e, "invalid_request")
	}
	if s.guestPass != nil {
		if with != "space:"+s.guestPass.GetString("space") {
			return omniError(e, "forbidden")
		}
	}
	var items []map[string]any
	err := s.app.RunInTransaction(func(tx core.App) error {
		isDM := false
		viewerID := ""
		if s.user != nil {
			viewerID = s.user.Id
		}
		switch {
		case s.guestPass != nil:
			if _, f := spaceRecord(tx, s.guestPass.GetString("space")); f != nil {
				return errGuestExpired
			}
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
		case personGroupTarget(e.App, with):
			channel = Tenant(e.App)
		default:
			var f *omniFailure
			channel, _, f = omniChatTarget(tx, s.user, strings.TrimPrefix(with, "@"), with, true)
			if f != nil || channel == Tenant(e.App) {
				return omniFail("not_found")
			}
			isDM = omniChatDMPattern.MatchString(channel)
		}
		if !isDM {
			rows, f := omniReadChatRecords(tx, channel, since, omniChatReadDefault, viewerID)
			if f != nil {
				return f
			}
			items = make([]map[string]any, 0, len(rows))
			for _, r := range rows {
				msg := map[string]any{
					"id":          r.Id,
					"created_at":  omniStamp(r.GetDateTime("created").Time()),
					"body":        r.GetString("body"),
					"author_id":   r.GetString("from_person"),
					"author_name": itemDataString(r, "author_name"),
					"author_kind": itemDataString(r, "author_kind"),
					"reply_to":    r.GetString("reply_to"),
				}
				if gp := itemDataString(r, "guest_pass"); gp != "" {
					msg["author_id"] = "guest:" + gp
					msg["author_role"] = "guest"
				}
				items = append(items, msg)
			}
			return nil
		}
		// DM: the pair's posts and the asks between them, one page of items.
		pair := strings.Split(channel, ":")
		filter := "(place = {:c} || (kind = 'ask' && place = '' && ((from_person = {:u1} && to_person = {:u2}) || (from_person = {:u2} && to_person = {:u1}))))"
		params := dbx.Params{"c": channel, "u1": pair[1], "u2": pair[2]}
		filter += omniHiddenRoomsFilter(tx, s.user.Id, params)
		var page dbx.Expression = dbx.NewExp("(items.kind != 'ask' OR items.project = '' OR items.project NOT IN (SELECT key FROM mm_projects WHERE hidden = true OR (private_owner != '' AND private_owner != {:viewer})))", dbx.Params{"viewer": s.user.Id})
		if since != "" {
			bound, f := omniSinceFilter(tx, since, filter, params)
			if f != nil {
				return f
			}
			page = dbx.And(page, bound)
		}
		rows, err := omniFindPage(tx, filter, page, since == "", omniChatReadDefault, params)
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		if since == "" {
			slices.Reverse(rows)
		}
		items = make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			at := omniStamp(r.GetDateTime("created").Time())
			if r.GetString("kind") != itemAsk {
				items = append(items, map[string]any{"id": r.Id, "created_at": at, "body": r.GetString("body"),
					"author_id": r.GetString("from_person"), "author_name": itemDataString(r, "author_name"),
					"author_kind": itemDataString(r, "author_kind"), "reply_to": r.GetString("reply_to")})
				continue
			}
			kind := "agent"
			if itemDataBool(r, "browser_origin") {
				kind = "human"
			}
			ask := map[string]any{"id": r.Id, "title": r.GetString("title"), "status": itemWireState(itemAsk, r.GetString("state")),
				"project_id": r.GetString("project"), "result": r.GetString("result")}
			if spaceID := itemDataString(r, "space_id"); spaceID != "" {
				ask["space_id"] = spaceID
			}
			items = append(items, map[string]any{"id": r.Id, "created_at": at, "body": r.GetString("body"),
				"author_id": r.GetString("from_person"), "author_name": itemDataString(r, "from_name"),
				"author_kind": kind, "reply_to": "", "kind": "ask", "ask": ask})
		}
		return nil
	})
	if errors.Is(err, errGuestExpired) {
		return spacePassWriteExpired(e)
	}
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]any{"channel": channel, "items": items})
}

func personSend(e *core.RequestEvent, s omniScope) error {
	var in struct {
		To        string `json:"to"`
		Body      string `json:"body"`
		Reply     string `json:"reply_to"`
		RequestID string `json:"request_id"`
	}
	if omniDecode(e, &in) != nil || len(in.Body) == 0 || len(in.Body) > omniMessageBodyLimit || !omniNoNUL(in.Body) ||
		(in.Reply != "" && !omniRecordID.MatchString(in.Reply)) || (in.RequestID != "" && !omniArgUUID(in.RequestID)) {
		return omniError(e, "invalid_request")
	}
	if f := omniSecretScan(in.Body, nil); f != nil {
		return omniWriteError(e, f)
	}
	if s.guestPass != nil {
		return personGuestSend(e, s, in.To, in.Body, in.Reply, in.RequestID)
	}
	var to, input string
	author := omniChatAuthor{user: s.user, device: s.device, kind: "human"}
	switch {
	case personGroupTarget(e.App, in.To):
		to = Tenant(e.App)
		input = Tenant(e.App)
	case strings.HasPrefix(in.To, "space:"):
		id := strings.TrimPrefix(in.To, "space:")
		if !omniRecordID.MatchString(id) {
			return omniError(e, "invalid_request")
		}
		author.space = id
		input = in.To
	case strings.HasPrefix(in.To, "@"):
		handle := strings.TrimPrefix(in.To, "@")
		if !omniChatHandlePattern.MatchString(handle) || omniChatHandleReserved(e.App, handle) {
			return omniError(e, "invalid_request")
		}
		to = handle
		input = in.To
	default:
		return omniError(e, "invalid_request")
	}
	result, f := omniChatPost(s.app, author, to, input, in.Body, in.RequestID, in.Reply, "")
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
	ttl := omniRequestTTL
	if in.TTLHours > 0 {
		ttl = time.Duration(in.TTLHours) * time.Hour
	}
	if s.guestPass != nil {
		return personGuestRequestCreate(e, s, in.To, in.ProjectID, in.SpaceID, in.Title, in.Body, in.RequestID, ttl)
	}
	// Deterministic synthetic origin UUID per user (same pattern as omni_v7_composer.go),
	// keeping idx_mm_requests_idem scoped per user and schema-valid without requiring a live session.
	originSession := uuid.NewSHA1(uuid.NameSpaceURL, []byte("megamind:"+Tenant(e.App)+":person:"+s.user.Id)).String()
	var item map[string]any
	err := s.app.RunInTransaction(func(tx core.App) error {
		if f := checkDeviceWrite(tx, s.user, s.device); f != nil {
			return f
		}
		txScope := omniScope{app: tx, user: s.user, device: s.device}
		if in.RequestID != "" {
			if replay, ok := omniReplay(txScope, originSession, requestID, []string{itemAsk}, func(r *core.Record) map[string]any {
				return omniUserRequestItem(tx, r, s.user.Id)
			}); ok {
				item = replay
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
		now := time.Now()
		var recent, open int
		if err := tx.DB().NewQuery("SELECT count(*) FROM items WHERE kind = 'ask' AND from_person = {:u} AND created > {:from}").
			Bind(dbx.Params{"u": s.user.Id, "from": omniDate(now.Add(-time.Minute))}).Row(&recent); err != nil {
			return err
		}
		if recent >= omniChatPostsPerMin {
			return omniFail("rate_limited")
		}
		_ = tx.DB().NewQuery("SELECT count(*) FROM items m WHERE m.kind = 'ask' AND " + itemAddressSQL("m", "actor", "v") + " AND m.state IN ('open','accepted','in_progress')").
			Bind(dbx.Params{"v": target.user.Id}).Row(&open)
		if open >= omniOpenRequestLimit {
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
		r.Set("state", stateOpen)
		r.Set("client_id", itemClient(originSession, requestID))
		r.Set("expires_at", now.Add(ttl))
		r.Set("updated", now)
		itemSetData(r, "from_name", omniOwnerName(s.user), "browser_origin", true, "space_id", in.SpaceID, "ttl", int64(ttl.Seconds()))
		if f := omniAdmitPersonItem(tx, target.user.Id, r); f != nil {
			return f
		}
		if err := tx.Save(r); err != nil {
			return err
		}
		if err := itemCreated(tx, r, now); err != nil {
			return err
		}
		item = omniUserRequestItem(tx, r, s.user.Id)
		return nil
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, item)
}
