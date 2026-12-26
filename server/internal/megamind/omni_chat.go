package megamind

import (
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// DM channel per pair, written by humans (web route) and agents (MCP tools)
// alike. Wake-ups are records in mm_chat_wakes: they feed the agent inbox
// and the SSE hint, so an agent only stops what it is doing when it was
// addressed on purpose.
const (
	omniChatTTL         = 90 * 24 * time.Hour // messages are pruned by the expiry cron
	omniChatPostsPerMin = 30                  // posts per author per minute
	omniChatExplicitMax = 5
	omniChatDigestMax   = 50
	omniChatWakeQueue   = 100 // unacked wakes per session (beyond it nobody is woken)
	omniChatReadDefault = 30  // chat_read page size
	omniChatDirectory   = 200 // users scanned for handle resolution / chat_members
)

// as "app online", but it executes nothing: it is never a wake target. Old
// builds announced themselves as harness "pi" with this exact note, so both
// shapes are recognised.
const (
	omniChatDesktopHarness = "desktop"
	omniChatDesktopNote    = "Desktop inbox; no agent execution"
)

func omniChatIsDesktop(agent *core.Record) bool {
	if agent == nil {
		return false
	}
	switch agent.GetString("harness") {
	case omniChatDesktopHarness:
		return true
	case "pi":
		return agent.GetString("note") == omniChatDesktopNote
	}
	return false
}

// A person handle: lowercase, set by the admin in users.handle; without it the
// email local-part is the handle (same identity omniOwnerName already shows).
var omniChatHandlePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// A mention is only a mention at a word boundary: "user@host" is an address,
// not a mention of @host.
var omniChatMentionPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_@.-])@([a-z][a-z0-9-]{1,31})`)

// A DM channel: the two PB ids sorted, so both sides compute the same id.
var omniChatDMPattern = regexp.MustCompile(`^dm:[a-z0-9]+:[a-z0-9]+$`)

// omniChatHandleReserved: `omni` is the group channel, `dm` the DM prefix and
// the `-pi` / `-agente` suffixes address the agent of a person. None of them
// can be a person handle without making an address ambiguous.
func omniChatHandleReserved(app core.App, handle string) bool {
	if handle == Tenant(app) || handle == "dm" || teamAddress(app, "@"+handle) != "" {
		return true
	}
	return strings.HasSuffix(handle, "-pi") || strings.HasSuffix(handle, "-agente")
}

// omniChatExplicitHandle is users.handle, the handle the admin set. It always
// wins over anybody's email local-part.
func omniChatExplicitHandle(user *core.Record) string {
	return strings.ToLower(strings.TrimSpace(user.GetString("handle")))
}

// omniChatDerivedHandle is the fallback candidate of a person without
// users.handle: the lowercased email local-part, only when it is a valid and
// non-reserved handle. It is still a candidate: it only becomes the handle of
// the person when nobody else derives or owns it (omniChatHandleIndex).
func omniChatDerivedHandle(app core.App, user *core.Record) string {
	candidate := strings.ToLower(strings.TrimSpace(omniOwnerFallback(user)))
	if !omniChatHandlePattern.MatchString(candidate) || omniChatHandleReserved(app, candidate) {
		return ""
	}
	return candidate
}

// omniChatHandleIndex maps user id to addressable handle over the whole
// directory: users.handle when set, else the email local-part *only* if
// exactly one person derives it and nobody owns it explicitly. Everyone else
// has no addressable handle (empty) until the admin sets users.handle.
func omniChatHandleIndex(app core.App, users []*core.Record) map[string]string {
	out := map[string]string{}
	explicit := map[string]struct{}{}
	derived := map[string][]string{}
	for _, u := range users {
		if h := omniChatExplicitHandle(u); h != "" {
			explicit[h] = struct{}{}
			out[u.Id] = h
			continue
		}
		if h := omniChatDerivedHandle(app, u); h != "" {
			derived[h] = append(derived[h], u.Id)
		}
	}
	for handle, ids := range derived {
		if len(ids) != 1 {
			continue // two people with the same local-part: neither is addressable
		}
		if _, taken := explicit[handle]; taken {
			continue
		}
		out[ids[0]] = handle
	}
	return out
}

// omniChatHandleOf is the single identity rule for one user; "" means the
// person has no addressable handle.
func omniChatHandleOf(app core.App, user *core.Record) string {
	if user == nil {
		return ""
	}
	if h := omniChatExplicitHandle(user); h != "" {
		return h
	}
	return omniChatHandleIndex(app, omniChatDirectoryUsers(app))[user.Id]
}

// omniChatBindHandleRule refuses a reserved users.handle on create and update:
// the collection field only enforces the shape, not the names the chat already
// uses for the group channel, the DM prefix and the agent suffixes.
func omniChatBindHandleRule(app core.App) {
	app.OnRecordValidate("users").BindFunc(func(e *core.RecordEvent) error {
		handle := omniChatExplicitHandle(e.Record)
		if handle != "" && (!omniChatHandlePattern.MatchString(handle) || omniChatHandleReserved(app, handle)) {
			return validation.Errors{"handle": validation.NewError("validation_reserved_handle",
				`Reserved handle: "`+Tenant(app)+`", "dm" and the -pi/-agente suffixes address channels and agents.`)}
		}
		return e.Next()
	})
}

// omniChatDirectoryUsers lists the partners the chat knows about. The team is
// small by construction; the scan is bounded and never paginated.
func omniChatDirectoryUsers(app core.App) []*core.Record {
	users, err := app.FindRecordsByFilter("users", "", "created", omniChatDirectory, 0)
	if err != nil {
		return nil
	}
	out := make([]*core.Record, 0, len(users))
	for _, u := range users {
		switch u.GetString("role") {
		case "admin", "user", "readonly":
			out = append(out, u)
		}
	}
	return out
}

// omniChatUserByHandle resolves a handle to its PB user. An explicit
// users.handle always wins over somebody else's email local-part; a local-part
// shared by two people addresses nobody (conflict).
func omniChatUserByHandle(app core.App, input string) (*core.Record, *omniFailure) {
	handle := strings.ToLower(strings.TrimPrefix(input, "@"))
	if omniChatHandleReserved(app, handle) {
		return nil, omniLookupMiss(app, "handle", input)
	}
	if user, err := app.FindFirstRecordByFilter("users", "handle = {:h}", dbx.Params{"h": handle}); err == nil {
		if _, f := omniCurrentUser(app, user.Id); f == nil {
			return user, nil
		}
		return nil, omniLookupMiss(app, "handle", input)
	}
	matches := []*core.Record{}
	for _, u := range omniChatDirectoryUsers(app) {
		if omniChatExplicitHandle(u) == "" && omniChatDerivedHandle(app, u) == handle {
			matches = append(matches, u)
		}
	}
	if len(matches) > 1 {
		// Ambiguous until the admin sets users.handle on one of them.
		return nil, omniFail("conflict")
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return nil, omniLookupMiss(app, "handle", input)
}

// omniChatPair sorts the two PB ids of a DM, so both sides compute the same
// channel id and the same member_a/member_b pair.
func omniChatPair(a, b string) (string, string) {
	if a > b {
		return b, a
	}
	return a, b
}

func omniChatDM(a, b string) string {
	a, b = omniChatPair(a, b)
	return "dm:" + a + ":" + b
}

// omniChatMention is one @token of the body: a person (@enzo) or the agent of
// a person (@enzo-pi, @enzo-agente).
type omniChatMention struct {
	handle string
	agent  bool
}

// omniChatMentions parses the body once: the stored mentions list and the wake
// targets come from the same pass.
func omniChatParseMentions(body string) []omniChatMention {
	out := []omniChatMention{}
	seen := map[string]struct{}{}
	for _, m := range omniChatMentionPattern.FindAllStringSubmatch(body, -1) {
		token := strings.TrimRight(m[2], "-")
		agent := false
		for _, suffix := range []string{"-pi", "-agente"} {
			if base := strings.TrimSuffix(token, suffix); base != token && omniChatHandlePattern.MatchString(base) {
				token, agent = base, true
				break
			}
		}
		if !omniChatHandlePattern.MatchString(token) {
			continue
		}
		key := token
		if agent {
			key += "-pi"
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, omniChatMention{handle: token, agent: agent})
	}
	return out
}

// omniChatHandles is what the mentions column stores: the handles named in the
// body, without the agent suffix, in order of appearance.
func omniChatHandles(mentions []omniChatMention) []string {
	out := []string{}
	for _, m := range mentions {
		if !slices.Contains(out, m.handle) {
			out = append(out, m.handle)
		}
	}
	return out
}

// omniChatAuthor is the authenticated principal of a post: a PB user, plus the
// agent session when the post came from the MCP surface.
type omniChatAuthor struct {
	space         string // set only by the device-person route
	device        *core.Record
	user          *core.Record
	kind          string // human | agent
	session       string
	label         string
	project       string
	stamp         *itemStamp
	requireOpenDM bool // Legacy v6 send requires an open session for implicit DMs
}

// omniChatTarget resolves the `to` / `channel` argument to a channel id and,
// for a DM, the partner on the other side. input is the original address if
// to was already resolved by the caller.
func omniChatTarget(app core.App, self *core.Record, to, input string, allowSelf bool) (string, *core.Record, *omniFailure) {
	if to == "" || to == Tenant(app) {
		return Tenant(app), nil, nil
	}
	var partner *core.Record
	switch {
	case omniActorAddress.MatchString(to):
		user, err := app.FindRecordById("users", strings.TrimPrefix(to, "actor:pb:"))
		if err != nil {
			return "", nil, omniLookupMiss(app, "actor", input)
		}
		if _, f := omniCurrentUser(app, user.Id); f != nil {
			return "", nil, omniLookupMiss(app, "actor", input)
		}
		partner = user
	case omniChatHandlePattern.MatchString(to):
		user, f := omniChatUserByHandle(app, to)
		if f != nil {
			return "", nil, f
		}
		partner = user
	default:
		return "", nil, omniFail("invalid_request")
	}
	if partner.Id == self.Id && !allowSelf {
		return "", nil, omniFailReason("self_address")
	}
	return omniChatDM(self.Id, partner.Id), partner, nil
}

// --- MCP tools ---------------------------------------------------------

// --- agent inbox -------------------------------------------------------

// --- web route ---------------------------------------------------------

// JSON, or multipart/form-data when the post carries files (same fields, plus
// attachments[]); the authorization and wake rules are identical.
func omniChatPostRoute(e *core.RequestEvent) error {
	multipart := omniChatIsMultipart(e)
	var user, device *core.Record
	var f *omniFailure
	if multipart {
		user, device, f = omniPrincipal(e)
	} else {
		user, f = omniBrowserUser(e)
	}
	if f != nil {
		return omniWriteError(e, f)
	}
	if role := user.GetString("role"); role != "admin" && role != "user" {
		return omniError(e, "forbidden")
	}
	if multipart {
		// Count attempts as well as saved posts: invalid uploads must not get
		// an unlimited number of body parses or bypass the quota in parallel.
		bucket := e.App.Store().GetOrSet("omni.chat.upload_rate", func() any { return &omniRateBucket{} }).(*omniRateBucket)
		if !bucket.rate(e, []string{user.Id}, []int{omniChatPostsPerMin}) {
			return omniError(e, "rate_limited")
		}
		if f := omniChatCheckRate(e.App, user.Id); f != nil {
			return omniWriteError(e, f)
		}
	}
	if device != nil {
		return omniChatAgentPostRoute(e, omniScope{app: e.App, user: user, device: device})
	}
	channel, body, replyTo, toSession, attachments, f := omniChatPostInput(e)
	// The spilled temp files of a multipart post are read while the record is
	// saved, so they are only dropped once the post is answered.
	defer func() {
		if e.Request.MultipartForm != nil {
			_ = e.Request.MultipartForm.RemoveAll()
		}
	}()
	if f != nil {
		return omniWriteError(e, f)
	}
	// An attachment is content of its own: only then may the body be empty.
	if (len(body) < 1 && len(attachments) == 0) || len(body) > omniMessageBodyLimit || !omniNoNUL(body) {
		return omniError(e, "invalid_request")
	}
	if channel != Tenant(e.App) && !omniChatHandlePattern.MatchString(channel) {
		return omniError(e, "invalid_request")
	}
	if replyTo != "" && !omniRecordID.MatchString(replyTo) {
		return omniError(e, "invalid_request")
	}
	payload, f := omniChatPostFiles(e.App, omniChatAuthor{user: user, kind: "human"}, channel, channel, body, "", replyTo, toSession, attachments, func(tx core.App) *omniFailure { return checkBrowserWrite(e, tx, user) })
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(http.StatusOK, payload)
}

func omniChatAgentPostRoute(e *core.RequestEvent, s omniScope) error {
	defer func() {
		if e.Request.MultipartForm != nil {
			_ = e.Request.MultipartForm.RemoveAll()
		}
	}()
	channel, body, replyTo, toSession, attachments, f := omniChatPostInput(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	agent, f := omniSession(s, e.Request.FormValue("session_id"))
	if f != nil {
		return omniWriteError(e, f)
	}
	requestID := e.Request.FormValue("request_id")
	if (len(body) < 1 && len(attachments) == 0) || len(body) > omniMessageBodyLimit || !omniNoNUL(body) ||
		(requestID != "" && !omniUUID.MatchString(requestID)) || (replyTo != "" && !omniRecordID.MatchString(replyTo)) {
		return omniError(e, "invalid_request")
	}
	author := omniChatAuthor{user: s.user, device: s.device, kind: "agent", session: agent.GetString("session_id"),
		label: agent.GetString("label"), project: agent.GetString("project")}
	payload, f := omniChatPostFiles(e.App, author, channel, channel, body, requestID, replyTo, toSession, attachments)
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(http.StatusOK, payload)
}

func omniChatPostInput(e *core.RequestEvent) (string, string, string, string, []*omniChatAttachment, *omniFailure) {
	if omniChatIsMultipart(e) {
		if err := e.Request.ParseMultipartForm(omniChatUploadMemory); err != nil {
			return "", "", "", "", nil, omniFail("invalid_request")
		}
		attachments, f := omniChatUploads(e.Request.MultipartForm.File["attachments"])
		if f != nil {
			return "", "", "", "", nil, f
		}
		return e.Request.FormValue("channel"), e.Request.FormValue("body"), e.Request.FormValue("reply_to"), e.Request.FormValue("to_session"), attachments, nil
	}
	var input struct {
		Channel   string `json:"channel"`
		Body      string `json:"body"`
		ReplyTo   string `json:"reply_to,omitempty"`
		ToSession string `json:"to_session,omitempty"`
	}
	if omniDecode(e, &input) != nil {
		return "", "", "", "", nil, omniFail("invalid_request")
	}
	return input.Channel, input.Body, input.ReplyTo, input.ToSession, nil, nil
}

// GET /api/omni/chat/channels — PB users only. Messages are listed and streamed
// straight from the collection API, but that API cannot tell a browser *which*
// DM channels exist: it has no DISTINCT, and the users collection is not
// readable by other partners, so the UI cannot even build a "dm:<a>:<b>" id on
// its own. This route is that directory: the group plus one entry per partner,
// with a preview of the last message so the UI can sort and badge the list.
func omniChatChannelsRoute(e *core.RequestEvent) error {
	user, _, f := omniPrincipal(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	items, err := chatChannels(e.App, user, nil)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	return e.JSON(200, map[string]any{"items": items})
}

func chatChannels(app core.App, user *core.Record, extra map[string]string) ([]map[string]any, error) {
	directory := omniChatDirectoryUsers(app)
	channels := []string{Tenant(app)}
	for _, partner := range directory {
		channels = append(channels, omniChatDM(user.Id, partner.Id))
	}
	for ch := range extra {
		channels = append(channels, ch)
	}
	keys, _ := json.Marshal(channels) // only strings
	// One indexed lookup per visible channel inside a single statement. Do not
	// load the full message history to compute previews or query unrelated DMs.
	// Messages of another user's private room are never a preview.
	var latest []*core.Record
	err := app.RecordQuery(omniItems).Where(dbx.NewExp(`id IN (
  SELECT (SELECT id FROM items WHERE place = requested.value
    AND (COALESCE(json_extract(data, '$.room_id'), '') = '' OR json_extract(data, '$.room_id') NOT IN (`+omniHiddenPrivateRoomsSQL("viewer")+`))
    ORDER BY created DESC, rowid DESC LIMIT 1)
  FROM json_each({:channels}) AS requested
 )`, dbx.Params{"channels": string(keys), "viewer": user.Id})).All(&latest)
	if err != nil {
		return nil, err
	}
	byChannel := make(map[string]*core.Record, len(latest))
	for _, r := range latest {
		byChannel[r.GetString("place")] = r
	}
	last := func(channel string) (string, any) {
		r := byChannel[channel]
		if r == nil {
			return "", nil
		}
		body := []rune(r.GetString("body"))
		if len(body) > 200 {
			body = body[:200]
		}
		at := omniStamp(r.GetDateTime("created").Time())
		return at, map[string]any{"id": r.Id, "author_kind": itemDataString(r, "author_kind"),
			"author_name": itemDataString(r, "author_name"), "author_label": itemDataString(r, "author_label"),
			"author_session": r.GetString("from_session"), "body": string(body),
			"body_placeholder": omniChatBodyIsPlaceholder(r), "created_at": at}
	}
	groupAt, groupLast := last(Tenant(app))
	items := []map[string]any{{"channel": Tenant(app), "kind": "group", "handle": "", "name": Name(app),
		"last_message_at": groupAt, "last_message": groupLast}}
	dms := []map[string]any{}
	handles := omniChatHandleIndex(app, directory)
	for _, partner := range directory {
		channel := omniChatDM(user.Id, partner.Id)
		at, message := last(channel)
		if partner.Id == user.Id && at == "" {
			continue
		}
		name := omniOwnerName(partner)
		if name == "" {
			name = handles[partner.Id]
		}
		// handle "" when the person has none: the DM channel still exists (the
		// browser addresses it by channel id), it just cannot be addressed by
		// handle from an agent.
		dms = append(dms, map[string]any{"channel": channel, "kind": "dm",
			"handle": handles[partner.Id], "name": name, "last_message_at": at, "last_message": message})
	}
	for channel, name := range extra {
		at, msg := last(channel)
		dms = append(dms, map[string]any{"channel": channel, "kind": "space", "name": name, "handle": "", "last_message_at": at, "last_message": msg})
	}
	// Most recent conversation first; the ones never used keep a stable order.
	sort.SliceStable(dms, func(i, j int) bool {
		left, right := dms[i]["last_message_at"].(string), dms[j]["last_message_at"].(string)
		if left != right {
			return left > right
		}
		if dms[i]["handle"] == dms[j]["handle"] {
			return dms[i]["channel"].(string) < dms[j]["channel"].(string)
		}
		return dms[i]["handle"].(string) < dms[j]["handle"].(string)
	})
	return append(items, dms...), nil
}

// GET /me/mentions is a newest-first feed. `since` is the exclusive
// upper bound (timestamp or message id); next_cursor goes back into `since`.
// An id cursor must itself be visible and mention this user. The id tie-break
// prevents lost messages when several posts have the same creation time.
func omniChatMentionsRoute(e *core.RequestEvent) error {
	user, _, f := omniDeviceUser(e)
	if f != nil {
		user, f = omniBrowserUser(e)
	}
	if f != nil {
		return omniWriteError(e, f)
	}
	limit := omniChatReadDefault
	if raw, ok := e.Request.URL.Query()["limit"]; ok {
		var err error
		if len(raw) != 1 {
			return omniError(e, "invalid_request")
		}
		limit, err = strconv.Atoi(raw[0])
		if err != nil || limit < 1 || limit > 100 {
			return omniError(e, "invalid_request")
		}
	}
	since := e.Request.URL.Query().Get("since")
	if since != "" && !omniArgChatSince(since) {
		return omniError(e, "invalid_request")
	}
	items := []map[string]any{}
	var next any
	handle := omniChatHandleOf(e.App, user)
	if handle == "" {
		return e.JSON(http.StatusOK, map[string]any{"items": items, "next_cursor": next})
	}
	// The writer strips -pi/-agente. Also accept the canonical agent token
	// in stored mentions, always scoped to the current user.
	filter := "(place = {:group} || place ~ {:dm}) && (data.mentions ~ {:person} || data.mentions ~ {:agent})"
	params := dbx.Params{"group": Tenant(e.App), "u": user.Id, "dm": ":" + user.Id,
		"person": `"` + handle + `"`, "agent": `"` + handle + `-pi"`}
	// Messages of another user's private room are not in the feed.
	filter += omniHiddenRoomsFilter(e.App, user.Id, params)
	// Newest first by (created, rowid): same-millisecond rows keep their
	// insertion order, the ID cursor's rowid is resolved in the query.
	var page dbx.Expression
	if since != "" {
		if omniRecordID.MatchString(since) {
			lookup := dbx.Params{"id": since}
			for key, value := range params {
				lookup[key] = value
			}
			cursor, err := e.App.FindFirstRecordByFilter(omniItems, "("+filter+") && id = {:id}", lookup)
			if err != nil {
				return omniError(e, "not_found")
			}
			page = dbx.NewExp("([[items.created]] < {:at} OR ([[items.created]] = {:at} AND "+
				"items.rowid < (SELECT rowid FROM {{items}} WHERE id = {:id})))",
				dbx.Params{"at": cursor.GetString("created"), "id": cursor.Id})
		} else {
			at, _ := time.Parse(time.RFC3339, since)
			page = dbx.NewExp("[[items.created]] < {:at}", dbx.Params{"at": omniDate(at)})
		}
	}
	records, err := omniFindPage(e.App, filter, page, true, limit+1, params)
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	if len(records) > limit {
		next = records[limit-1].Id
		records = records[:limit]
	}
	for _, r := range records {
		items = append(items, omniChatMessageItem(r))
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}
