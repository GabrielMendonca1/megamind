package megamind

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const (
	spacePassBearerPrefix = "mm_pass_"
	spacePassInvitePrefix = "mm_invite_"
	spacePassDefaultTTL   = 24 * time.Hour
	spacePassMaxTTL       = 30 * 24 * time.Hour
	spacePassInviteMaxTTL = 24 * time.Hour
	spacePassMaxPerSpace  = 50
)

var spacePassExchangeRate omniRateBucket

func spacePassRandomToken(prefix string) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}

func spacePassBearer(e *core.RequestEvent) string {
	h := e.Request.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return ""
	}
	tok := strings.TrimPrefix(h, "Bearer ")
	if !strings.HasPrefix(tok, spacePassBearerPrefix) {
		return ""
	}
	body := strings.TrimPrefix(tok, spacePassBearerPrefix)
	if len(body) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(body); err != nil {
		return ""
	}
	return tok
}

func spacePassHandle(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if (unicode.IsSpace(r) || r == '-' || r == '_' || r == '.') && !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "guest"
	}
	return s
}

func spacePassStatus(r *core.Record, now time.Time) string {
	if !r.GetDateTime("revoked_at").IsZero() {
		return "revoked"
	}
	if !r.GetDateTime("expires_at").Time().After(now) {
		return "expired"
	}
	if !r.GetDateTime("exchanged_at").IsZero() && r.GetString("credential_hash") != "" {
		return "active"
	}
	if !r.GetDateTime("invite_expires_at").Time().After(now) {
		return "expired"
	}
	return "pending"
}

func spacePassWriteExpired(e *core.RequestEvent) error {
	return e.JSON(410, map[string]any{
		"error": map[string]any{
			"code":    "guest_expired",
			"message": "This space pass has expired or been revoked.",
		},
	})
}

// personSpacePassAuth authenticates a Space-scoped guest bearer token on /person/* routes.
// Returns (pass, handled, err). When handled is true, the response was already written.
func personSpacePassAuth(e *core.RequestEvent) (*core.Record, bool, error) {
	tok := spacePassBearer(e)
	if tok == "" {
		return nil, false, nil
	}
	now := time.Now()
	pass, err := e.App.FindFirstRecordByFilter("mm_space_passes", "credential_hash = {:hash}", dbx.Params{"hash": omniHash(tok)})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, true, omniError(e, "unauthenticated")
	}
	if err != nil {
		return nil, true, omniError(e, "upstream_unavailable")
	}
	if !pass.GetDateTime("revoked_at").IsZero() || !pass.GetDateTime("expires_at").Time().After(now) {
		return nil, true, spacePassWriteExpired(e)
	}
	if _, f := spaceRecord(e.App, pass.GetString("space")); f != nil {
		return nil, true, spacePassWriteExpired(e)
	}
	// Throttle last_used_at writes to once per minute per pass.
	lastUsed := pass.GetDateTime("last_used_at").Time()
	if lastUsed.IsZero() || now.Sub(lastUsed) >= time.Minute {
		_, _ = e.App.DB().NewQuery(`UPDATE mm_space_passes SET last_used_at = {:now} WHERE id = {:id}`).
			Bind(dbx.Params{"id": pass.Id, "now": omniDate(now)}).Execute()
	}
	return pass, false, nil
}

func registerSpacePassRoutes(g *router.RouterGroup[*core.RequestEvent]) {
	g.GET("/spaces/{id}/passes", personRoute(personPassList))
	g.POST("/spaces/{id}/passes", personRoute(personPassCreate))
	g.DELETE("/spaces/{id}/passes/{passId}", personRoute(personPassRevoke))
	g.POST("/passes/exchange", personPassExchange)
	g.POST("/passes/self/revoke", personRoute(personPassSelfRevoke))
}

func personPassItem(r *core.Record, now time.Time) map[string]any {
	item := map[string]any{
		"id":                r.Id,
		"space_id":          r.GetString("space"),
		"created_by":        r.GetString("created_by"),
		"guest_name":        r.GetString("guest_name"),
		"guest_handle":      r.GetString("guest_handle"),
		"role":              "guest",
		"status":            spacePassStatus(r, now),
		"device_label":      r.GetString("device_label"),
		"invite_expires_at": omniStamp(r.GetDateTime("invite_expires_at").Time()),
		"expires_at":        omniStamp(r.GetDateTime("expires_at").Time()),
		"created_at":        omniStamp(r.GetDateTime("created").Time()),
	}
	if t := r.GetDateTime("exchanged_at").Time(); !t.IsZero() {
		item["exchanged_at"] = omniStamp(t)
	}
	if t := r.GetDateTime("revoked_at").Time(); !t.IsZero() {
		item["revoked_at"] = omniStamp(t)
	}
	if t := r.GetDateTime("last_used_at").Time(); !t.IsZero() {
		item["last_used_at"] = omniStamp(t)
	}
	return item
}

func personPassList(e *core.RequestEvent, s omniScope) error {
	if s.guestPass != nil {
		return omniError(e, "forbidden")
	}
	spaceID := e.Request.PathValue("id")
	if !omniRecordID.MatchString(spaceID) {
		return omniError(e, "invalid_request")
	}
	if _, f := joinedSpace(s.app, spaceID, s.user.Id); f != nil {
		return omniWriteError(e, f)
	}
	rows, err := s.app.FindRecordsByFilter("mm_space_passes", "space = {:space}", "-created,-id", 0, 0, dbx.Params{"space": spaceID})
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	now := time.Now()
	items := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		items = append(items, personPassItem(r, now))
	}
	return e.JSON(200, map[string]any{"items": items})
}

func personPassCreate(e *core.RequestEvent, s omniScope) error {
	if s.guestPass != nil {
		return omniError(e, "forbidden")
	}
	spaceID := e.Request.PathValue("id")
	if !omniRecordID.MatchString(spaceID) {
		return omniError(e, "invalid_request")
	}
	var in struct {
		GuestName string `json:"guest_name"`
		TTLHours  int    `json:"ttl_hours"`
	}
	if omniDecode(e, &in) != nil {
		return omniError(e, "invalid_request")
	}
	guestName := strings.TrimSpace(in.GuestName)
	if guestName == "" || len(guestName) > 80 || !omniNoNUL(guestName) || in.TTLHours < 0 || in.TTLHours > int(spacePassMaxTTL/time.Hour) {
		return omniError(e, "invalid_request")
	}
	ttl := spacePassDefaultTTL
	if in.TTLHours > 0 {
		ttl = time.Duration(in.TTLHours) * time.Hour
	}
	inviteToken, err := spacePassRandomToken(spacePassInvitePrefix)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	now := time.Now()
	expiresAt := now.Add(ttl)
	inviteExpiresAt := now.Add(spacePassInviteMaxTTL)
	if inviteExpiresAt.After(expiresAt) {
		inviteExpiresAt = expiresAt
	}
	var resp map[string]any
	err = s.app.RunInTransaction(func(tx core.App) error {
		if f := directoryCheckDeviceWrite(tx, s.user, s.device); f != nil {
			return f
		}
		sp, f := joinedSpace(tx, spaceID, s.user.Id)
		if f != nil {
			return f
		}
		activeCount, err := tx.CountRecords("mm_space_passes",
			dbx.HashExp{"space": spaceID},
			dbx.NewExp("revoked_at = '' AND expires_at > {:now}", dbx.Params{"now": omniDate(now)}),
		)
		if err != nil {
			return err
		}
		if activeCount >= spacePassMaxPerSpace {
			return omniFail("rate_limited")
		}
		col, err := tx.FindCollectionByNameOrId("mm_space_passes")
		if err != nil {
			return err
		}
		r := core.NewRecord(col)
		r.Set("space", spaceID)
		r.Set("created_by", s.user.Id)
		r.Set("guest_name", guestName)
		r.Set("guest_handle", spacePassHandle(guestName))
		r.Set("invite_hash", omniHash(inviteToken))
		r.Set("invite_expires_at", inviteExpiresAt)
		r.Set("expires_at", expiresAt)
		if err := tx.Save(r); err != nil {
			return err
		}
		origin := strings.TrimRight(BaseURL(), "/")
		if origin == "" {
			scheme := "https"
			if e.Request.TLS == nil && strings.HasPrefix(e.Request.Host, "127.0.0.1") || strings.HasPrefix(e.Request.Host, "localhost") {
				scheme = "http"
			}
			origin = scheme + "://" + e.Request.Host
		}
		joinURL := origin + APIPrefix() + "/person/passes/exchange?token=" + url.QueryEscape(inviteToken)
		resp = personPassItem(r, now)
		resp["space_name"] = sp.GetString("name")
		resp["invite_token"] = inviteToken
		resp["join_url"] = joinURL
		return nil
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(201, resp)
}

func personPassRevoke(e *core.RequestEvent, s omniScope) error {
	if s.guestPass != nil {
		return omniError(e, "forbidden")
	}
	spaceID, passID := e.Request.PathValue("id"), e.Request.PathValue("passId")
	if !omniRecordID.MatchString(spaceID) || !omniRecordID.MatchString(passID) {
		return omniError(e, "invalid_request")
	}
	err := s.app.RunInTransaction(func(tx core.App) error {
		if f := directoryCheckDeviceWrite(tx, s.user, s.device); f != nil {
			return f
		}
		if _, f := joinedSpace(tx, spaceID, s.user.Id); f != nil {
			return f
		}
		r, err := tx.FindFirstRecordByFilter("mm_space_passes", "id = {:id} && space = {:space}", dbx.Params{"id": passID, "space": spaceID})
		if errors.Is(err, sql.ErrNoRows) {
			return omniFail("not_found")
		}
		if err != nil {
			return err
		}
		if r.GetDateTime("revoked_at").IsZero() {
			r.Set("revoked_at", time.Now())
		}
		// Wipe any unredeemed invite hash, but keep credential_hash so callers
		// presenting the revoked bearer receive an explicit 410 guest_expired.
		r.Set("invite_hash", "")
		return tx.Save(r)
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]any{"id": passID, "status": "revoked"})
}

func personPassSelfRevoke(e *core.RequestEvent, s omniScope) error {
	if s.guestPass == nil {
		return omniError(e, "forbidden")
	}
	err := s.app.RunInTransaction(func(tx core.App) error {
		r, err := tx.FindRecordById("mm_space_passes", s.guestPass.Id)
		if errors.Is(err, sql.ErrNoRows) {
			return omniFail("not_found")
		}
		if err != nil {
			return err
		}
		if r.GetDateTime("revoked_at").IsZero() {
			r.Set("revoked_at", time.Now())
		}
		r.Set("invite_hash", "")
		return tx.Save(r)
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]any{"id": s.guestPass.Id, "status": "revoked"})
}

func personPassExchange(e *core.RequestEvent) error {
	e.Response.Header().Set("Megamind-Person-API", "1")
	e.Response.Header().Set("Megamind-Person-Features", personFeaturesHeader)
	ip := e.RealIP()
	if !spacePassExchangeRate.rate(e, []string{"pass_exchange:" + ip}, []int{20}) {
		return omniError(e, "rate_limited")
	}
	var in struct {
		InviteToken string `json:"invite_token"`
		DeviceLabel string `json:"device_label"`
	}
	if omniDecode(e, &in) != nil {
		return omniError(e, "invalid_request")
	}
	tok := strings.TrimSpace(in.InviteToken)
	label := strings.TrimSpace(in.DeviceLabel)
	if !strings.HasPrefix(tok, spacePassInvitePrefix) || len(tok) != len(spacePassInvitePrefix)+64 || len(label) > 80 || !omniNoNUL(label) {
		return omniError(e, "invalid_request")
	}
	bearer, err := spacePassRandomToken(spacePassBearerPrefix)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	now := time.Now()
	var resp map[string]any
	err = e.App.RunInTransaction(func(tx core.App) error {
		pass, err := tx.FindFirstRecordByFilter("mm_space_passes", "invite_hash = {:hash}", dbx.Params{"hash": omniHash(tok)})
		if errors.Is(err, sql.ErrNoRows) {
			return omniFail("unauthenticated")
		}
		if err != nil {
			return err
		}
		if !pass.GetDateTime("revoked_at").IsZero() || !pass.GetDateTime("exchanged_at").IsZero() ||
			!pass.GetDateTime("invite_expires_at").Time().After(now) || !pass.GetDateTime("expires_at").Time().After(now) {
			return omniFail("unauthenticated")
		}
		sp, f := spaceRecord(tx, pass.GetString("space"))
		if f != nil {
			return f
		}
		pass.Set("invite_hash", "")
		pass.Set("credential_hash", omniHash(bearer))
		pass.Set("exchanged_at", now)
		pass.Set("last_used_at", now)
		if label != "" {
			pass.Set("device_label", label)
		}
		if err := tx.Save(pass); err != nil {
			return err
		}
		origin := strings.TrimRight(BaseURL(), "/")
		if origin == "" {
			scheme := "https"
			if e.Request.TLS == nil && (strings.HasPrefix(e.Request.Host, "127.0.0.1") || strings.HasPrefix(e.Request.Host, "localhost")) {
				scheme = "http"
			}
			origin = scheme + "://" + e.Request.Host
		}
		resp = map[string]any{
			"pass_id":      pass.Id,
			"bearer":       bearer,
			"role":         "guest",
			"company_slug": Tenant(),
			"company_name": strings.ToUpper(Tenant()),
			"hub_origin":   origin,
			"api_prefix":   APIPrefix(),
			"space_id":     sp.Id,
			"space_name":   sp.GetString("name"),
			"guest_name":   pass.GetString("guest_name"),
			"guest_handle": pass.GetString("guest_handle"),
			"expires_at":   omniStamp(pass.GetDateTime("expires_at").Time()),
		}
		return nil
	})
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, resp)
}

func personActiveSpaceGuests(app core.App, spaceID string, now time.Time) []*core.Record {
	rows, err := app.FindRecordsByFilter("mm_space_passes",
		"space = {:space} && revoked_at = '' && exchanged_at != '' && expires_at > {:now}",
		"created,id", 0, 0,
		dbx.Params{"space": spaceID, "now": omniDate(now)},
	)
	if err != nil {
		return nil
	}
	return rows
}

func personGuestPeople(e *core.RequestEvent, s omniScope) error {
	now := time.Now()
	spaceID := s.guestPass.GetString("space")
	sp, f := spaceRecord(s.app, spaceID)
	if f != nil {
		return spacePassWriteExpired(e)
	}
	memberIDs := sp.GetStringSlice("members")
	ownerID := sp.GetString("owner")
	users := omniChatDirectoryUsers(s.app)
	handles := omniChatHandleIndex(users)
	usersByID := map[string]*core.Record{}
	for _, u := range users {
		usersByID[u.Id] = u
	}
	projRec, err := s.app.FindRecordById("mm_projects", sp.GetString("project"))
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	projKey := projRec.GetString("key")
	spaceBranch := sp.GetString("branch")
	sessionsByOwner := omniRecentSessionsByOwner(s.app, now)

	items := make([]map[string]any, 0, len(memberIDs)+2)
	for _, uid := range memberIDs {
		u := usersByID[uid]
		if u == nil {
			continue
		}
		online, appOnline := false, false
		agents := []map[string]any{}
		for _, a := range sessionsByOwner[u.Id] {
			if a.GetBool("hidden") || a.GetString("harness") == "mcp" {
				continue
			}
			last := a.GetDateTime("last_seen").Time()
			if omniChatIsDesktop(a) {
				if now.Sub(last) <= omniActiveWindow {
					appOnline = true
				}
				continue
			}
			state := omniSessionStatus(a, now)
			if state == "closed" {
				continue
			}
			// Guests only see agents scoped to this Space's project/branch.
			if a.GetString("project") != projKey {
				continue
			}
			branch := a.GetString("branch")
			if branch != "" && spaceBranch != "" && branch != spaceBranch {
				continue
			}
			if omniAgentStatus(a, now) != "recent" {
				online = true
			}
			agents = append(agents, map[string]any{
				"session_id": a.GetString("session_id"),
				"project":    projKey,
				"branch":     branch,
				"label":      a.GetString("label"),
				"note":       "", // a guest never reads a session's note
				"state":      state,
				"busy":       state == "working",
				"last_seen":  omniStamp(last),
			})
		}
		role := "member"
		if uid == ownerID {
			role = "owner"
		}
		items = append(items, map[string]any{
			"id":         u.Id,
			"name":       omniOwnerName(u),
			"handle":     handles[u.Id],
			"role":       role,
			"online":     online || appOnline,
			"app_online": appOnline,
			"agents":     agents,
		})
	}
	for _, g := range personActiveSpaceGuests(s.app, spaceID, now) {
		items = append(items, map[string]any{
			"id":         "guest:" + g.Id,
			"name":       g.GetString("guest_name"),
			"handle":     g.GetString("guest_handle"),
			"role":       "guest",
			"online":     !g.GetDateTime("last_used_at").IsZero() && now.Sub(g.GetDateTime("last_used_at").Time()) <= omniActiveWindow,
			"app_online": false,
			"agents":     []map[string]any{},
			"expires_at": omniStamp(g.GetDateTime("expires_at").Time()),
		})
	}
	return e.JSON(200, map[string]any{"items": items})
}

func personGuestConversations(e *core.RequestEvent, s omniScope) error {
	spaceID := s.guestPass.GetString("space")
	sp, f := spaceRecord(s.app, spaceID)
	if f != nil {
		return spacePassWriteExpired(e)
	}
	ch := "space:" + spaceID
	item := map[string]any{
		"id":         ch,
		"kind":       "space",
		"name":       sp.GetString("name"),
		"role":       "guest",
		"expires_at": omniStamp(s.guestPass.GetDateTime("expires_at").Time()),
		"last_at":    "",
		"preview":    "",
	}
	rows, err := s.app.FindRecordsByFilter("mm_chat_messages", "channel = {:c}", "-created,-id", 1, 0, dbx.Params{"c": ch})
	if err == nil && len(rows) > 0 {
		item["last_at"] = omniStamp(rows[0].GetDateTime("created").Time())
		item["preview"] = rows[0].GetString("body")
	}
	return e.JSON(200, map[string]any{"items": []map[string]any{item}})
}

func personGuestSend(e *core.RequestEvent, s omniScope, to, body, replyTo, requestID string) error {
	spaceID := s.guestPass.GetString("space")
	if to != "space:"+spaceID {
		return omniError(e, "forbidden")
	}
	var messageID string
	channel := "space:" + spaceID
	err := s.app.RunInTransaction(func(tx core.App) error {
		// Revalidate pass + space inside the write transaction.
		pass, err := tx.FindRecordById("mm_space_passes", s.guestPass.Id)
		if err != nil || !pass.GetDateTime("revoked_at").IsZero() || !pass.GetDateTime("expires_at").Time().After(time.Now()) {
			return errGuestExpired
		}
		if _, f := spaceRecord(tx, spaceID); f != nil {
			return errGuestExpired
		}
		if replyTo != "" {
			parent, err := tx.FindFirstRecordByFilter("mm_chat_messages", "id = {:id} && channel = {:c}", dbx.Params{"id": replyTo, "c": channel})
			if errors.Is(err, sql.ErrNoRows) || parent == nil {
				return omniFail("not_found")
			}
			if err != nil {
				return err
			}
		}
		now := time.Now()
		recent, err := tx.CountRecords("mm_chat_messages",
			dbx.HashExp{"guest_pass": pass.Id},
			dbx.NewExp("created > {:from}", dbx.Params{"from": omniDate(now.Add(-time.Minute))}),
		)
		if err != nil {
			return err
		}
		if recent >= omniChatPostsPerMin {
			return omniFail("rate_limited")
		}
		if requestID != "" {
			if existing, err := tx.FindFirstRecordByFilter("mm_chat_messages", "guest_pass = {:g} && request_id = {:rid}", dbx.Params{"g": pass.Id, "rid": requestID}); err == nil {
				messageID = existing.Id
				return nil
			}
		}
		col, err := tx.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		r := core.NewRecord(col)
		r.Set("channel", channel)
		r.Set("space", spaceID)
		r.Set("author_kind", "human")
		r.Set("author_name", pass.GetString("guest_name"))
		r.Set("guest_pass", pass.Id)
		r.Set("body", body)
		r.Set("mentions", []string{})
		if replyTo != "" {
			r.Set("reply_to", replyTo)
		}
		if requestID != "" {
			r.Set("request_id", requestID)
		}
		r.Set("expires_at", now.Add(omniChatTTL))
		if err := tx.Save(r); err != nil {
			return err
		}
		messageID = r.Id
		return nil
	})
	if errors.Is(err, errGuestExpired) {
		return spacePassWriteExpired(e)
	}
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, map[string]any{"message_id": messageID, "channel": channel})
}

var errGuestExpired = errors.New("guest_expired")

func personGuestRequestCreate(e *core.RequestEvent, s omniScope, to, projectID, spaceID, title, body, requestID string, ttl time.Duration) error {
	allowedSpace := s.guestPass.GetString("space")
	if spaceID != allowedSpace {
		return omniError(e, "forbidden")
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	originSession := uuid.NewSHA1(uuid.NameSpaceURL, []byte("megamind:"+Tenant()+":guest:"+s.guestPass.Id)).String()
	var item map[string]any
	err := s.app.RunInTransaction(func(tx core.App) error {
		now := time.Now()
		pass, err := tx.FindRecordById("mm_space_passes", s.guestPass.Id)
		if err != nil || !pass.GetDateTime("revoked_at").IsZero() || !pass.GetDateTime("expires_at").Time().After(now) {
			return errGuestExpired
		}
		sp, f := spaceRecord(tx, allowedSpace)
		if f != nil {
			return errGuestExpired
		}
		handle := strings.TrimPrefix(to, "@")
		users := omniChatDirectoryUsers(tx)
		handles := omniChatHandleIndex(users)
		var targetUser *core.Record
		for _, u := range users {
			if strings.EqualFold(handles[u.Id], handle) {
				targetUser = u
				break
			}
		}
		if targetUser == nil || !slices.Contains(sp.GetStringSlice("members"), targetUser.Id) {
			return omniFail("forbidden")
		}
		projRec, err := tx.FindRecordById("mm_projects", sp.GetString("project"))
		if err != nil {
			return omniFail("upstream_unavailable")
		}
		spaceProj := projRec.GetString("key")
		if projectID != "" && projectID != spaceProj {
			return omniFail("forbidden")
		}
		if existing, err := tx.FindFirstRecordByFilter("mm_requests", "from_session = {:s} && request_id = {:r}", dbx.Params{"s": originSession, "r": requestID}); err == nil {
			item = omniUserRequestItem(tx, existing, "")
			return nil
		}
		recent, err := tx.CountRecords("mm_requests",
			dbx.HashExp{"from_session": originSession},
			dbx.NewExp("created > {:from}", dbx.Params{"from": omniDate(now.Add(-time.Minute))}),
		)
		if err != nil {
			return err
		}
		if recent >= omniChatPostsPerMin {
			return omniFail("rate_limited")
		}
		open, err := tx.CountRecords("mm_requests", dbx.HashExp{"to_kind": "actor", "to_value": targetUser.Id},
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
		r.Set("from_owner_name", pass.GetString("guest_name"))
		r.Set("from_label", pass.GetString("guest_name")+" (guest)")
		r.Set("from_role", "guest")
		r.Set("browser_origin", true)
		r.Set("to_kind", "actor")
		r.Set("to_value", targetUser.Id)
		r.Set("to_owner", targetUser.Id)
		r.Set("project", spaceProj)
		r.Set("space_id", allowedSpace)
		r.Set("title", title)
		r.Set("body", body)
		r.Set("status", "sent")
		r.Set("request_id", requestID)
		r.Set("expires_at", now.Add(ttl))
		r.Set("updated_at", now)
		if f := omniAdmitPersonItem(tx, targetUser.Id, r); f != nil {
			return f
		}
		if err := tx.Save(r); err != nil {
			return err
		}
		if _, err := tx.DB().NewQuery(`INSERT INTO mm_person_ttl (kind,item,seconds) VALUES ('request',{:id},{:seconds})`).Bind(dbx.Params{"id": r.Id, "seconds": int64(ttl.Seconds())}).Execute(); err != nil {
			return err
		}
		item = omniUserRequestItem(tx, r, "")
		return nil
	})
	if errors.Is(err, errGuestExpired) {
		return spacePassWriteExpired(e)
	}
	if err != nil {
		return companyWriteFailure(e, err)
	}
	return e.JSON(200, item)
}
