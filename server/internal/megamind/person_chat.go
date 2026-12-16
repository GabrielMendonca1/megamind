package megamind

import (
	"database/sql"
	"errors"
	"slices"
	"sort"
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
		if spaceSessionsEnabled() {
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
	handles := omniChatHandleIndex(users)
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
				"note":       omniViewerNote(a, s.user),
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

func personGroupTarget(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	ch := strings.ToLower(omniChatChannel())
	return lower == ch || lower == "#"+ch || lower == "#geral" || lower == "#general"
}

func personDMSinceFilter(tx core.App, since, chatFilter string, chatParams dbx.Params, reqFilter string, reqParams dbx.Params) (dbx.Expression, dbx.Expression, *omniFailure) {
	if since == "" {
		return nil, nil, nil
	}
	if omniRecordID.MatchString(since) {
		chatLookup := dbx.Params{"since_id": since}
		for k, v := range chatParams {
			chatLookup[k] = v
		}
		if rec, err := tx.FindFirstRecordByFilter("mm_chat_messages", "("+chatFilter+") && id = {:since_id}", chatLookup); err == nil {
			at := rec.GetDateTime("created").String()
			c := dbx.Params{"since": at, "since_id": since}
			chatPage := dbx.NewExp("([[mm_chat_messages.created]] > {:since} OR ([[mm_chat_messages.created]] = {:since} AND mm_chat_messages.rowid > (SELECT rowid FROM {{mm_chat_messages}} WHERE id = {:since_id})))", c)
			reqPage := dbx.NewExp("[[mm_requests.created]] >= {:since}", c)
			return chatPage, reqPage, nil
		}
		reqLookup := dbx.Params{"since_id": since}
		for k, v := range reqParams {
			reqLookup[k] = v
		}
		if rec, err := tx.FindFirstRecordByFilter("mm_requests", "("+reqFilter+") && id = {:since_id}", reqLookup); err == nil {
			at := rec.GetDateTime("created").String()
			c := dbx.Params{"since": at, "since_id": since}
			chatPage := dbx.NewExp("[[mm_chat_messages.created]] > {:since}", c)
			reqPage := dbx.NewExp("([[mm_requests.created]] > {:since} OR ([[mm_requests.created]] = {:since} AND mm_requests.rowid > (SELECT rowid FROM {{mm_requests}} WHERE id = {:since_id})))", c)
			return chatPage, reqPage, nil
		}
		return nil, nil, omniFail("not_found")
	}
	at, err := time.Parse(time.RFC3339, since)
	if err != nil {
		return nil, nil, omniFail("invalid_request")
	}
	c := dbx.Params{"since": omniDate(at)}
	return dbx.NewExp("[[mm_chat_messages.created]] > {:since}", c), dbx.NewExp("[[mm_requests.created]] > {:since}", c), nil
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
		case personGroupTarget(with):
			channel = omniChatChannel()
		default:
			var f *omniFailure
			channel, _, f = omniChatTarget(tx, s.user, strings.TrimPrefix(with, "@"), with, true)
			if f != nil || channel == omniChatChannel() {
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
					"author_id":   r.GetString("author"),
					"author_name": r.GetString("author_name"),
					"author_kind": r.GetString("author_kind"),
					"reply_to":    r.GetString("reply_to"),
				}
				if gp := r.GetString("guest_pass"); gp != "" {
					msg["author_id"] = "guest:" + gp
					msg["author_role"] = "guest"
				}
				items = append(items, msg)
			}
			return nil
		}
		// DM: merge chat messages and tracked requests between the pair on read.
		pair := strings.Split(channel, ":")
		u1, u2 := pair[1], pair[2]
		chatFilter, chatParams := "channel = {:c}", dbx.Params{"c": channel}
		chatFilter += omniHiddenRoomsFilter(tx, s.user.Id, chatParams)
		reqFilter := "board_state = '' && ((from_owner = {:u1} && to_owner = {:u2}) || (from_owner = {:u2} && to_owner = {:u1}))"
		reqParams := dbx.Params{"u1": u1, "u2": u2}
		chatPage, reqPage, f := personDMSinceFilter(tx, since, chatFilter, chatParams, reqFilter, reqParams)
		if f != nil {
			return f
		}
		hideHiddenProjects := dbx.NewExp("(project = '' OR project NOT IN (SELECT key FROM mm_projects WHERE hidden = true OR (private_owner != '' AND private_owner != {:viewer})))", dbx.Params{"viewer": s.user.Id})
		if reqPage != nil {
			reqPage = dbx.And(reqPage, hideHiddenProjects)
		} else {
			reqPage = hideHiddenProjects
		}
		chatRows, err := omniFindPage(tx, "mm_chat_messages", chatFilter, chatPage, since == "", omniChatReadDefault, chatParams)
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		reqRows, err := omniFindPage(tx, "mm_requests", reqFilter, reqPage, since == "", omniChatReadDefault, reqParams)
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		if since == "" {
			slices.Reverse(chatRows)
			slices.Reverse(reqRows)
		}
		type dmEntry struct {
			at   time.Time
			item map[string]any
		}
		entries := make([]dmEntry, 0, len(chatRows)+len(reqRows))
		for _, r := range chatRows {
			at := r.GetDateTime("created").Time()
			entries = append(entries, dmEntry{at: at, item: map[string]any{
				"id":          r.Id,
				"created_at":  omniStamp(at),
				"body":        r.GetString("body"),
				"author_id":   r.GetString("author"),
				"author_name": r.GetString("author_name"),
				"author_kind": r.GetString("author_kind"),
				"reply_to":    r.GetString("reply_to"),
			}})
		}
		for _, r := range reqRows {
			at := r.GetDateTime("created").Time()
			kind := "agent"
			if r.GetBool("browser_origin") {
				kind = "human"
			}
			ask := map[string]any{
				"id":         r.Id,
				"title":      r.GetString("title"),
				"status":     r.GetString("status"),
				"project_id": r.GetString("project"),
				"result":     r.GetString("result"),
			}
			if spaceID := r.GetString("space_id"); spaceID != "" {
				ask["space_id"] = spaceID
			}
			entries = append(entries, dmEntry{at: at, item: map[string]any{
				"id":          r.Id,
				"created_at":  omniStamp(at),
				"body":        r.GetString("body"),
				"author_id":   r.GetString("from_owner"),
				"author_name": r.GetString("from_owner_name"),
				"author_kind": kind,
				"reply_to":    "",
				"kind":        "ask",
				"ask":         ask,
			}})
		}
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
		if len(entries) > omniChatReadDefault {
			if since == "" {
				entries = entries[len(entries)-omniChatReadDefault:]
			} else {
				entries = entries[:omniChatReadDefault]
			}
		}
		items = make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			items = append(items, entry.item)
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
	if f := omniV7Scan(in.Body, nil); f != nil {
		return omniWriteError(e, f)
	}
	if s.guestPass != nil {
		return personGuestSend(e, s, in.To, in.Body, in.Reply, in.RequestID)
	}
	var to, input string
	author := omniChatAuthor{user: s.user, device: s.device, kind: "human"}
	switch {
	case personGroupTarget(in.To):
		to = omniChatChannel()
		input = omniChatChannel()
	case strings.HasPrefix(in.To, "space:"):
		id := strings.TrimPrefix(in.To, "space:")
		if !omniRecordID.MatchString(id) {
			return omniError(e, "invalid_request")
		}
		author.space = id
		input = in.To
	case strings.HasPrefix(in.To, "@"):
		handle := strings.TrimPrefix(in.To, "@")
		if !omniChatHandlePattern.MatchString(handle) || omniChatHandleReserved(handle) {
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
	if !omniChatHandlePattern.MatchString(handle) || omniChatHandleReserved(handle) {
		return omniError(e, "invalid_request")
	}
	if f := omniV7Scan([]any{in.Title, in.Body}, nil); f != nil {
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
	originSession := uuid.NewSHA1(uuid.NameSpaceURL, []byte("megamind:"+Tenant()+":person:"+s.user.Id)).String()
	var item map[string]any
	err := s.app.RunInTransaction(func(tx core.App) error {
		if f := directoryCheckDeviceWrite(tx, s.user, s.device); f != nil {
			return f
		}
		txScope := omniScope{app: tx, user: s.user, device: s.device}
		if in.RequestID != "" {
			if replay, ok := omniReplay(txScope, "mm_requests", "from_session", originSession, requestID, func(r *core.Record) map[string]any {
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
		recent, err := tx.CountRecords("mm_requests", dbx.HashExp{"from_owner": s.user.Id}, dbx.NewExp("created > {:from}", dbx.Params{"from": omniDate(now.Add(-time.Minute))}))
		if err != nil {
			return err
		}
		if recent >= omniChatPostsPerMin {
			return omniFail("rate_limited")
		}
		open, err := tx.CountRecords("mm_requests", dbx.HashExp{"to_kind": "actor", "to_value": target.user.Id},
			dbx.In("status", "sent", "accepted", "in_progress"))
		if err == nil && open >= omniOpenRequestLimit {
			return omniFail("rate_limited")
		}
		col, err := tx.FindCollectionByNameOrId("mm_requests")
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		r := core.NewRecord(col)
		r.Set("from_session", originSession)
		r.Set("from_device", s.device.Id)
		r.Set("from_owner", s.user.Id)
		r.Set("from_via", omniSenderVia(s.device))
		r.Set("from_owner_name", omniOwnerName(s.user))
		r.Set("from_label", "")
		r.Set("browser_origin", true)
		r.Set("to_kind", "actor")
		r.Set("to_value", target.user.Id)
		r.Set("to_owner", target.user.Id)
		r.Set("project", project)
		r.Set("space_id", in.SpaceID)
		r.Set("title", in.Title)
		r.Set("body", in.Body)
		r.Set("status", "sent")
		r.Set("request_id", requestID)
		r.Set("expires_at", now.Add(ttl))
		r.Set("updated_at", now)
		if f := omniAdmitPersonItem(tx, target.user.Id, r); f != nil {
			return f
		}
		if err := tx.Save(r); err != nil {
			return err
		}
		if _, err := tx.DB().NewQuery(`INSERT INTO mm_person_ttl (kind,item,seconds) VALUES ('request',{:id},{:seconds})`).Bind(dbx.Params{"id": r.Id, "seconds": int64(ttl.Seconds())}).Execute(); err != nil {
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
