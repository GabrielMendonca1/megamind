package megamind

import (
	"cmp"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	validation "github.com/go-ozzo/ozzo-validation/v4"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// DM channel per pair, written by humans (web route) and agents (MCP tools)
// alike. A wake-up is a receipt: it feeds the agent inbox and the SSE hint, so
// an agent only stops what it is doing when it was addressed on purpose.
const (
	omniChatTTL         = 90 * 24 * time.Hour // messages are pruned by the expiry cron
	omniChatPostsPerMin = 30                  // posts per author per minute
	omniChatExplicitMax = 5
	omniChatWakeQueue   = 100 // unacked wakes per session (beyond it nobody is woken)
	omniChatReadDefault = 30  // chat_read page size
	omniChatDirectory   = 200 // users scanned for handle resolution / chat_members
)

// The desktop presence counts as "app online", but it executes nothing: it is never a wake target. Old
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
	harness := agent.GetString("harness")
	return harness == omniChatDesktopHarness || harness == "pi" && agent.GetString("note") == omniChatDesktopNote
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
	explicit := map[string]bool{}
	derived := map[string][]string{}
	for _, u := range users {
		if h := omniChatExplicitHandle(u); h != "" {
			explicit[h] = true
			out[u.Id] = h
			continue
		}
		if h := omniChatDerivedHandle(app, u); h != "" {
			derived[h] = append(derived[h], u.Id)
		}
	}
	for handle, ids := range derived {
		if len(ids) == 1 && !explicit[handle] {
			out[ids[0]] = handle
		}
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
	return slices.DeleteFunc(users, func(u *core.Record) bool {
		role := u.GetString("role")
		return role != "admin" && role != "user" && role != "readonly"
	})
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
	var match *core.Record
	for _, u := range omniChatDirectoryUsers(app) {
		if omniChatExplicitHandle(u) == "" && omniChatDerivedHandle(app, u) == handle {
			if match != nil {
				return nil, omniFail("conflict")
			}
			match = u
		}
	}
	if match != nil {
		return match, nil
	}
	return nil, omniLookupMiss(app, "handle", input)
}

// Sort the pair so both sides compute the same DM channel.
func omniChatDM(a, b string) string {
	return "dm:" + min(a, b) + ":" + max(a, b)
}

// The stored mentions and the wake targets both name people in order of
// appearance: @enzo, @enzo-pi and @enzo-agente all reach the same person.
func omniChatParseMentions(body string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, m := range omniChatMentionPattern.FindAllStringSubmatch(body, -1) {
		token := strings.TrimRight(m[2], "-")
		for _, suffix := range []string{"-pi", "-agente"} {
			if base, ok := strings.CutSuffix(token, suffix); ok && omniChatHandlePattern.MatchString(base) {
				token = base
				break
			}
		}
		if !seen[token] && omniChatHandlePattern.MatchString(token) {
			seen[token] = true
			out = append(out, token)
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
	requireOpenDM bool // POST /send without hold_when_offline: the person needs an open session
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
		user, f := omniCurrentUser(app, strings.TrimPrefix(to, "actor:pb:"))
		if f != nil {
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

// --- web route ---------------------------------------------------------

// JSON, or multipart/form-data when the post carries files (same fields, plus
// attachments[]); the authorization and wake rules are identical. A computer
// posts as one of its sessions, only with files: text goes by send_message.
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
	var input struct {
		Channel   string `json:"channel"`
		Body      string `json:"body"`
		ReplyTo   string `json:"reply_to,omitempty"`
		ToSession string `json:"to_session,omitempty"`
	}
	var attachments []*omniChatAttachment
	if multipart {
		// Count attempts as well as saved posts: invalid uploads must not get
		// an unlimited number of body parses or bypass the quota in parallel.
		if !omniUploadAllowed(e, "omni.chat.upload_rate", user.Id) {
			return omniError(e, "rate_limited")
		}
		if f := omniChatCheckRate(e.App, user.Id); f != nil {
			return omniWriteError(e, f)
		}
		defer omniRemoveUploads(e)
		if err := e.Request.ParseMultipartForm(omniChatUploadMemory); err != nil {
			return omniError(e, "invalid_request")
		}
		attachments, f = omniChatUploads(e.Request.MultipartForm.File["attachments"])
		if f != nil {
			return omniWriteError(e, f)
		}
		input.Channel = e.Request.FormValue("channel")
		input.Body = e.Request.FormValue("body")
		input.ReplyTo = e.Request.FormValue("reply_to")
		input.ToSession = e.Request.FormValue("to_session")
	} else if omniDecode(e, &input) != nil {
		return omniError(e, "invalid_request")
	}
	author, requestID := omniChatAuthor{user: user, kind: "human"}, ""
	if device != nil {
		agent, f := omniSession(omniScope{app: e.App, user: user, device: device}, e.Request.FormValue("session_id"))
		if f != nil {
			return omniWriteError(e, f)
		}
		author = omniChatAuthor{user: user, device: device, kind: "agent", session: agent.GetString("session_id"),
			label: agent.GetString("label"), project: agent.GetString("project")}
		requestID = e.Request.FormValue("request_id")
	} else if input.Channel != Tenant(e.App) && !omniChatHandlePattern.MatchString(input.Channel) {
		return omniError(e, "invalid_request")
	}
	// An attachment is content of its own: only then may the body be empty.
	if (input.Body == "" && len(attachments) == 0) || len(input.Body) > omniMessageBodyLimit || !omniNoNUL(input.Body) ||
		(requestID != "" && !omniUUID.MatchString(requestID)) || (input.ReplyTo != "" && !omniRecordID.MatchString(input.ReplyTo)) {
		return omniError(e, "invalid_request")
	}
	return personAnswer(e)(omniChatPostFiles(e, author, input.Channel, input.Channel, input.Body, requestID, input.ReplyTo, input.ToSession, attachments))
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
		at := omniStamp(r.GetDateTime("created").Time())
		data := itemData(r)
		return at, map[string]any{"id": r.Id, "author_kind": omniArgString(data, "author_kind"),
			"author_name": omniArgString(data, "author_name"), "author_label": omniArgString(data, "author_label"),
			"author_session": r.GetString("from_session"), "body": omniTruncateRunes(r.GetString("body"), 200),
			"body_placeholder": omniChatStoredAttachments(r).placeholder(r), "created_at": at}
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
		name := cmp.Or(omniOwnerName(partner), handles[partner.Id])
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
	slices.SortStableFunc(dms, func(a, b map[string]any) int {
		return cmp.Or(
			cmp.Compare(b["last_message_at"].(string), a["last_message_at"].(string)),
			cmp.Compare(a["handle"].(string), b["handle"].(string)),
			cmp.Compare(a["channel"].(string), b["channel"].(string)))
	})
	return append(items, dms...), nil
}

// GET /me/mentions is a newest-first feed. `since` is the exclusive
// upper bound (timestamp or message id); next_cursor goes back into `since`.
// An id cursor must itself be visible and mention this user. The id tie-break
// prevents lost messages when several posts have the same creation time.
func omniChatMentionsRoute(e *core.RequestEvent) error {
	user, f := omniChatReader(e)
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
	records, f := omniFindPage(e.App, filter, params, nil, since, limit+1, true)
	if f != nil {
		return omniWriteError(e, f)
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
