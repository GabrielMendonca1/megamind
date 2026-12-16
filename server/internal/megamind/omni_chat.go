package megamind

import (
	"database/sql"
	"encoding/json"
	"errors"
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
func omniChatHandleReserved(handle string) bool {
	if handle == omniChatChannel() || handle == "dm" {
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
func omniChatDerivedHandle(user *core.Record) string {
	candidate := strings.ToLower(strings.TrimSpace(omniOwnerName(user)))
	if !omniChatHandlePattern.MatchString(candidate) || omniChatHandleReserved(candidate) {
		return ""
	}
	return candidate
}

// omniChatHandleIndex maps user id to addressable handle over the whole
// directory: users.handle when set, else the email local-part *only* if
// exactly one person derives it and nobody owns it explicitly. Everyone else
// has no addressable handle (empty) until the admin sets users.handle.
func omniChatHandleIndex(users []*core.Record) map[string]string {
	out := map[string]string{}
	explicit := map[string]struct{}{}
	derived := map[string][]string{}
	for _, u := range users {
		if h := omniChatExplicitHandle(u); h != "" {
			explicit[h] = struct{}{}
			out[u.Id] = h
			continue
		}
		if h := omniChatDerivedHandle(u); h != "" {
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
	return omniChatHandleIndex(omniChatDirectoryUsers(app))[user.Id]
}

// omniChatBindHandleRule refuses a reserved users.handle on create and update:
// the collection field only enforces the shape, not the names the chat already
// uses for the group channel, the DM prefix and the agent suffixes.
func omniChatBindHandleRule(app core.App) {
	app.OnRecordValidate("users").BindFunc(func(e *core.RecordEvent) error {
		handle := omniChatExplicitHandle(e.Record)
		if handle != "" && (!omniChatHandlePattern.MatchString(handle) || omniChatHandleReserved(handle)) {
			return validation.Errors{"handle": validation.NewError("validation_reserved_handle",
				`Reserved handle: "`+omniChatChannel()+`", "dm" and the -pi/-agente suffixes address channels and agents.`)}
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
	if omniChatHandleReserved(handle) {
		return nil, omniLookupMiss("handle", input)
	}
	if user, err := app.FindFirstRecordByFilter("users", "handle = {:h}", dbx.Params{"h": handle}); err == nil {
		if _, f := omniCurrentUser(app, user.Id); f == nil {
			return user, nil
		}
		return nil, omniLookupMiss("handle", input)
	}
	matches := []*core.Record{}
	for _, u := range omniChatDirectoryUsers(app) {
		if omniChatExplicitHandle(u) == "" && omniChatDerivedHandle(u) == handle {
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
	return nil, omniLookupMiss("handle", input)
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
	v7            *omniV7Metadata
	requireOpenDM bool // Legacy v6 send requires an open session for implicit DMs
}

// omniChatTarget resolves the `to` / `channel` argument to a channel id and,
// for a DM, the partner on the other side. input is the original address if
// to was already resolved by the caller.
func omniChatTarget(app core.App, self *core.Record, to, input string, allowSelf bool) (string, *core.Record, *omniFailure) {
	if to == "" || to == omniChatChannel() {
		return omniChatChannel(), nil, nil
	}
	var partner *core.Record
	switch {
	case omniActorAddress.MatchString(to):
		user, err := app.FindRecordById("users", strings.TrimPrefix(to, "actor:pb:"))
		if err != nil {
			return "", nil, omniLookupMiss("actor", input)
		}
		if _, f := omniCurrentUser(app, user.Id); f != nil {
			return "", nil, omniLookupMiss("actor", input)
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

func omniChatMessageItem(r *core.Record) map[string]any {
	mentions := omniStringList(r, "mentions")
	if mentions == nil {
		mentions = []string{}
	}
	return omniWithSender(map[string]any{
		"from": omniFrom(r.GetString("author_kind"), r.GetString("author_name"), r.GetString("author_label"), r.GetString("author_session"), r.GetString("project")),
		"id":   r.Id, "channel": r.GetString("channel"), "author_kind": r.GetString("author_kind"),
		"author_name": r.GetString("author_name"), "author_label": r.GetString("author_label"),
		"author_session": r.GetString("author_session"), "project": r.GetString("project"),
		"body": r.GetString("body"), "mentions": mentions, "reply_to": r.GetString("reply_to"),
		// Always present (empty when the message is pure text): a client detects
		// attachment support by this key.
		"attachments": omniChatAttachmentItems(r),
		// The body was generated from the attachment names, not typed: a new
		// client hides it and renders the files instead.
		"body_placeholder": omniChatBodyIsPlaceholder(r),
		"request_id":       r.GetString("request_id"),
		"created_at":       omniStamp(r.GetDateTime("created").Time()),
	}, r.GetString("from_owner_id"), r.GetString("from_via"))
}

func omniChatSelfSessionFailure() *omniFailure {
	return &omniFailure{Code: "invalid_request", Message: "The destination cannot be the sending session itself."}
}

// omniChatPost is the one write path of the chat: both the MCP tool and the
// web route go through it, so the wake rules cannot drift apart.
func omniChatPost(app core.App, author omniChatAuthor, to, input, body, requestID, replyTo, toSession string) (map[string]any, *omniFailure) {
	return omniChatPostFiles(app, author, to, input, body, requestID, replyTo, toSession, nil)
}

// omniChatPostFiles is omniChatPost with attachments; the text path calls it
// with none.
func omniChatPostFiles(app core.App, author omniChatAuthor, to, input, body, requestID, replyTo, toSession string, attachments []*omniChatAttachment, guards ...func(core.App) *omniFailure) (map[string]any, *omniFailure) {
	var out map[string]any
	err := app.RunInTransaction(func(tx core.App) error {
		for _, guard := range guards {
			if f := guard(tx); f != nil {
				return f
			}
		}
		var failure *omniFailure
		out, failure = omniChatPostTx(tx, author, to, input, body, requestID, replyTo, toSession, attachments)
		if failure != nil {
			return failure
		}
		return nil
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	return out, nil
}

func omniChatPostTx(app core.App, author omniChatAuthor, to, input, body, requestID, replyTo, toSession string, attachments []*omniChatAttachment) (map[string]any, *omniFailure) {
	if f := directoryCheckUser(app, author.user.Id); f != nil {
		return nil, f
	}
	if author.device != nil {
		if f := directoryCheckDeviceWrite(app, author.user, author.device); f != nil {
			return nil, f
		}
	}
	if author.v7 == nil {
		if f := omniLegacyScan(body, attachments); f != nil {
			return nil, f
		}
	}
	var channel string
	var partner *core.Record
	if author.space != "" {
		if _, f := joinedSpace(app, author.space, author.user.Id); f != nil {
			return nil, f
		}
		channel = "space:" + author.space
	} else {
		var f *omniFailure
		channel, partner, f = omniChatTarget(app, author.user, to, input, toSession != "")
		if f != nil {
			return nil, f
		}
	}
	privateRoomOwner := ""
	if room := author.v7.chatRoom(); channel == omniChatChannel() && room != "" {
		roomRec, err := app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": room})
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// Not a catalog room: the post stays on the group channel.
		case err != nil:
			return nil, omniFail("upstream_unavailable")
		default:
			if privOwner := roomRec.GetString("private_owner"); privOwner != "" {
				if privOwner != author.user.Id {
					return nil, omniFail("not_found")
				}
				privateRoomOwner = privOwner
				channel = omniPrivateRoomChannel(privOwner, room)
			}
		}
	}
	var direct, ownerCopy *core.Record
	if toSession != "" {
		if !omniUUID.MatchString(toSession) || partner == nil {
			return nil, omniFail("invalid_request")
		}
		var err error
		direct, err = app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": toSession})
		if err != nil {
			return nil, omniLookupMiss("session", toSession)
		}
		if direct.GetBool("hidden") {
			return nil, omniFail("not_found")
		}
		if direct.GetString("owner") != partner.Id {
			return nil, omniFail("forbidden")
		}
		if toSession == author.session {
			return nil, omniChatSelfSessionFailure()
		}
		if omniChatIsDesktop(direct) {
			return nil, &omniFailure{Code: "invalid_request", Message: "to_session must name an agent session, not the desktop app."}
		}
	}
	if requestID != "" {
		if existing, err := app.FindFirstRecordByFilter("mm_chat_messages", "author = {:a} && request_id = {:r}",
			dbx.Params{"a": author.user.Id, "r": requestID}); err == nil {
			return omniChatReplay(app, existing, author.user.Id)
		}
	}
	if author.requireOpenDM && partner != nil && direct == nil {
		now := time.Now()
		online, err := omniPersonOnline(app, partner.Id, now)
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if !online {
			label := (&omniTarget{kind: "person", user: partner}).descriptor(app)["label"].(string)
			return nil, &omniFailure{Code: "no_active_session", Message: label + " has no open session; use request_create (or delegate) to leave it in their inbox."}
		}
	}
	if f := omniChatCheckRate(app, author.user.Id); f != nil {
		return nil, f
	}
	col, err := app.FindCollectionByNameOrId("mm_chat_messages")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	mentions := omniChatParseMentions(omniPartsMentionText(author.v7, body))
	files := make([]any, 0, len(attachments))
	meta := make([]omniChatAttachmentMeta, 0, len(attachments))
	names := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		files = append(files, attachment.file)
		meta = append(meta, omniChatAttachmentMeta{File: attachment.file.Name,
			Name: attachment.name, Size: attachment.size, Mime: attachment.mime})
		names = append(names, attachment.name)
	}
	if body == "" && len(names) > 0 {
		// Old clients and notifications read only the body: never leave it empty.
		body = omniChatPlaceholderBody(names)
	}
	message := core.NewRecord(col)
	if author.space != "" {
		message.Set("space", author.space)
	}
	message.Set("channel", channel)
	// This hub routes private room posts; a later repair tells its group
	// posts apart from those of hubs that did not.
	message.Set("room_routed", true)
	message.Set("author_kind", author.kind)
	message.Set("author", author.user.Id)
	message.Set("from_owner_id", author.user.Id)
	message.Set("from_via", omniSenderVia(author.device))
	message.Set("author_name", omniChatHandleOf(app, author.user))
	if partner != nil {
		// The two sides of the DM, read by the List/View rule of the collection.
		memberA, memberB := omniChatPair(author.user.Id, partner.Id)
		message.Set("member_a", memberA)
		message.Set("member_b", memberB)
	} else if privateRoomOwner != "" {
		// Private room messages are scoped solely to their owner.
		message.Set("member_a", privateRoomOwner)
		message.Set("member_b", privateRoomOwner)
	}
	message.Set("author_session", author.session)
	message.Set("author_label", author.label)
	message.Set("project", author.project)
	if author.v7 != nil && author.v7.privateOrigin != "" {
		message.Set("private_session", author.v7.privateOrigin)
		message.Set("author_session", "")
		message.Set("author_label", "")
	}
	message.Set("body", body)
	message.Set("mentions", omniChatHandles(mentions))
	message.Set("request_id", requestID)
	if len(attachments) > 0 {
		message.Set("attachments", files)
		message.Set("attachments_meta", meta)
	}
	if replyTo != "" {
		parent, err := app.FindRecordById("mm_chat_messages", replyTo)
		if err != nil || parent.GetString("channel") != channel {
			return nil, omniFail("not_found") // never reply across channels
		}
		message.Set("reply_to", replyTo)
		// A reply in a thread a personal session opened returns to that
		// session: from the partner it asked, or from its own owner.
		if row := omniLivePersonalSession(app, parent.GetString("author_session"), time.Now()); row != nil && direct == nil {
			switch {
			case partner != nil && row.GetString("owner") == partner.Id:
				direct = row
			case row.GetString("owner") == author.user.Id && row.GetString("session_id") != author.session:
				ownerCopy = row
			}
		}
	}
	omniStoreV7Metadata(message, author.v7)
	if partner != nil && direct == nil {
		if f := omniAdmitPersonItem(app, partner.Id, message); f != nil {
			return nil, f
		}
	}
	message.Set("expires_at", time.Now().Add(omniChatTTL))
	if err := app.Save(message); err != nil {
		// Concurrent replay of the same (author, request_id) loses the unique
		// index race; the contract still promises the replay.
		if requestID != "" {
			if existing, err := app.FindFirstRecordByFilter("mm_chat_messages", "author = {:a} && request_id = {:r}",
				dbx.Params{"a": author.user.Id, "r": requestID}); err == nil {
				return omniChatReplay(app, existing, author.user.Id)
			}
		}
		return nil, omniFail("upstream_unavailable")
	}
	if author.space != "" || author.v7 != nil && author.v7.suppressWake {
		return omniChatResponse(app, message, []map[string]any{}), nil
	}
	woken, err := omniChatWake(app, message, author, partner, mentions, direct)
	if err == nil && ownerCopy != nil {
		// The owner's own answer in the thread also reaches the personal
		// session that opened it.
		_, err = omniChatWake(app, message, author, author.user, nil, ownerCopy)
	}
	if err != nil {
		return nil, omniCommandError(err)
	}
	if partner == nil && len(mentions) == 0 && len(woken) > 0 {
		// Digest wakes move to the latest message; retain the original receipt.
		encoded, _ := json.Marshal(woken)
		if _, err := app.DB().NewQuery("UPDATE mm_chat_messages SET digest_woken = {:w} WHERE id = {:id}").Bind(dbx.Params{"w": string(encoded), "id": message.Id}).Execute(); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
	}
	return omniChatResponse(app, message, woken), nil
}

// omniChatResponse describes a post; woken == nil means the message already
// existed and the wake list is read back from the stored records.
// omniChatReplay answers a repeated (author, request_id) post with the stored
// message while the author may still see it; a private room repair can have
// moved the author's own post out of reach.
func omniChatReplay(app core.App, existing *core.Record, author string) (map[string]any, *omniFailure) {
	if !omniChatMessageVisible(app, existing, author) {
		return nil, omniFail("not_found")
	}
	return omniChatResponse(app, existing, nil), nil
}

func omniChatResponse(app core.App, message *core.Record, woken []map[string]any) map[string]any {
	replayed := woken == nil
	if replayed {
		if json.Unmarshal([]byte(message.GetString("digest_woken")), &woken) != nil || woken == nil {
			woken = omniChatWokenOf(app, message.Id)
		}
	}
	delivery := omniChatDelivery(app, woken)
	if message.GetString("channel") != omniChatChannel() {
		wake, err := app.FindFirstRecordByFilter("mm_chat_wakes", "message = {:m} && recipient != ''", dbx.Params{"m": message.Id})
		if err == nil && wake.GetString("session") != "" {
			now := time.Now()
			a, _ := omniFindPersonSession(app, message, wake.GetString("recipient"), "chat", wake.Id, now)
			delivery = omniPersonDelivery(a, now)
		} else if err == nil {
			omniWithHeldReason(app, delivery, wake.GetString("recipient"), message.GetString("project"))
		}
	}
	return map[string]any{"message_id": message.Id, "channel": message.GetString("channel"),
		"woken": woken, "held": delivery["state"] == "held", "replayed": replayed, "delivery": delivery}
}
func omniChatWokenOf(app core.App, messageID string) []map[string]any {
	woken := []map[string]any{}
	wakes, err := app.FindRecordsByFilter("mm_chat_wakes", "message = {:m} && session != ''", "created,id", 0, 0, dbx.Params{"m": messageID})
	if err != nil {
		return woken
	}
	for _, wake := range wakes {
		item := map[string]any{"handle": "", "session_id": wake.GetString("session"), "label": ""}
		if agent, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": wake.GetString("session")}); err == nil {
			if agent.GetBool("hidden") {
				continue
			}
			item["label"] = agent.GetString("label")
			if owner, err := app.FindRecordById("users", agent.GetString("owner")); err == nil {
				item["handle"] = omniChatHandleOf(app, owner)
			}
		}
		woken = append(woken, item)
	}
	return woken
}

// A channel receipt names a representative session: prefer one that can
// process the post now, then one that is working.
func omniChatDelivery(app core.App, woken []map[string]any) map[string]any {
	result := map[string]any{"state": "held"}
	now := time.Now()
	for _, wake := range woken {
		a, _ := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": wake["session_id"]})
		d := omniDelivery(a, now)
		if d["state"] == "live" {
			return d
		}
		if result["state"] == "held" && d["state"] == "queued" {
			result = d
		}
	}
	return result
}

func omniChatWake(app core.App, message *core.Record, author omniChatAuthor, partner *core.Record, mentions []omniChatMention, direct *core.Record) ([]map[string]any, error) {
	targets := []*core.Record{}
	seen := map[string]bool{}
	add := func(user *core.Record) {
		if user == nil || seen[user.Id] || !omniChatChannelMember(message, user.Id) {
			return
		}
		seen[user.Id] = true
		targets = append(targets, user)
	}
	add(partner)
	if direct == nil && partner == nil {
		for _, mention := range mentions {
			if user, f := omniChatUserByHandle(app, mention.handle); f == nil && user.Id != author.user.Id {
				add(user)
			}
		}
	}
	explicit := len(targets) != 0
	digest := !explicit && len(mentions) == 0 && message.GetString("channel") == omniChatChannel()
	if digest {
		users, err := app.FindRecordsByFilter("users", `role = 'user' || role = 'admin' || role = 'readonly'`, "created,id", 0, 0)
		if err != nil {
			return nil, err
		}
		for _, user := range users {
			if user.Id != author.user.Id {
				add(user)
			}
		}
	}
	woken := []map[string]any{}
	now := time.Now()
	col, err := app.FindCollectionByNameOrId("mm_chat_wakes")
	if err != nil {
		return nil, err
	}
	mode, err := omniRouting(app)
	if err != nil {
		return nil, err
	}
	accepted := 0
	for _, target := range targets {
		if (!digest && accepted >= omniChatExplicitMax) || (digest && accepted >= omniChatDigestMax) {
			break
		}
		a := direct
		if a == nil {
			switch {
			case !omniStrictAddressing():
				if partner != nil {
					a, err = omniFindPersonSession(app, message, target.Id, "chat", "", now)
				} else {
					a, err = omniFindInboxSession(app, target.Id, message.GetString("project"), now)
				}
			case partner == nil && !digest && message.GetString("channel") == omniChatChannel() && omniUnscopedProject(message.GetString("project")):
				// A mention in the company channel without a project is a
				// notice in the app: no session of any project takes it.
			case partner != nil || !digest:
				// A direct message or a mention: the person's session in the
				// message's project, by the same rule as every person item.
				a, err = omniFindPersonSession(app, message, target.Id, "chat", "", now)
			default:
				a, err = omniFindInboxSession(app, target.Id, message.GetString("project"), now)
			}
			if err != nil {
				return nil, err
			}
		} else if !a.GetBool("hidden") && (a.GetBool("closed") || a.GetDateTime("last_seen").Time().Before(now.Add(-omniRecentWindow))) {
			if mode != omniRoutingLegacy {
				return nil, omniFail("no_active_session")
			}
			continue
		}
		if digest && (a == nil || omniStrictAddressing() && !omniCollab(app)) {
			// Channel traffic never enters a session's conversation; only a
			// session that follows the task gets a status line (below).
			continue
		}
		if digest && omniCollab(app) {
			var task *core.Record
			if author.v7 != nil {
				task = author.v7.digestTask
			}
			follows, err := omniV7FollowsEvent(app, a, message, task)
			if err != nil {
				return nil, err
			}
			if !follows {
				continue
			}
		}

		saved := false
		err := app.RunInTransaction(func(tx core.App) error {
			var session string
			if a != nil {
				session = a.GetString("session_id")
			}
			var superseded *core.Record
			if digest {
				var err error
				superseded, err = tx.FindFirstRecordByFilter("mm_chat_wakes", "session = {:s} && digest = true && acked_at = ''", dbx.Params{"s": session})
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if session != "" {
				pending, err := tx.CountRecords("mm_chat_wakes", dbx.HashExp{"session": session, "acked_at": ""})
				if err != nil {
					return err
				}
				if superseded != nil {
					pending--
				}
				if pending >= omniChatWakeQueue {
					if !digest && mode != omniRoutingLegacy {
						return omniFail("rate_limited")
					}
					if partner == nil || direct != nil {
						return nil
					}
					// Keep the legacy held receipt, but persist an unbound wake
					// instead of silently suppressing the accepted DM.
					a, session = nil, ""
				}
			}
			if superseded != nil {
				// Delete and replace atomically. An ID-only ack for the old
				// digest must never consume the replacement.
				if err := tx.Delete(superseded); err != nil {
					return err
				}
			}
			wake := core.NewRecord(col)
			wake.Set("message", message.Id)
			wake.Set("explicit", explicit)
			wake.Set("digest", digest)
			if direct == nil && !digest {
				wake.Set("recipient", target.Id)
			}
			if a != nil {
				wake.Set("session", session)
				wake.Set("device", a.GetString("device"))
			}
			saved = true
			return tx.Save(wake)
		})
		if err != nil {
			return nil, err
		}
		if !saved {
			continue
		}
		accepted++
		if a != nil && !a.GetBool("hidden") {
			woken = append(woken, map[string]any{"handle": omniChatHandleOf(app, target), "session_id": a.GetString("session_id"), "label": a.GetString("label")})
		}
	}
	return woken, nil
}

// --- MCP tools ---------------------------------------------------------

func omniToolChatPost(s omniScope, args map[string]any) (any, *omniFailure) {
	agent, f := omniSession(s, omniArgString(args, "session_id"))
	if f != nil {
		return nil, f
	}
	if agent.GetBool("hidden") {
		return nil, omniFail("forbidden")
	}
	author := omniChatAuthor{user: s.user, device: s.device, kind: "agent", session: agent.GetString("session_id"),
		label: agent.GetString("label"), project: agent.GetString("project")}
	to := omniArgString(args, "to")
	return omniChatPost(s.app, author, to, to, omniArgString(args, "body"),
		omniArgString(args, "request_id"), omniArgString(args, "reply_to"), omniArgString(args, "to_session"))
}

func omniToolChatRead(s omniScope, args map[string]any) (any, *omniFailure) {
	if _, f := omniSession(s, omniArgString(args, "session_id")); f != nil {
		return nil, f
	}
	input := omniArgString(args, "channel")
	channel, _, f := omniChatTarget(s.app, s.user, input, input, true)
	if f != nil {
		return nil, f
	}
	records, f := omniReadChatRecords(s.app, channel, omniArgString(args, "since"), omniArgInt(args, "limit", omniChatReadDefault))
	if f != nil {
		return nil, f
	}
	items, f := omniChatConversationItems(s.app, s.user.Id, records)
	if f != nil {
		return nil, f
	}
	return map[string]any{"channel": channel, "items": items}, nil
}

// A chat post is stored even if it wakes nobody. Wakes survive ack until the
// message expires, so their absence also identifies older held posts.
func omniChatConversationItems(app core.App, sender string, records []*core.Record) ([]map[string]any, *omniFailure) {
	items := make([]map[string]any, 0, len(records))
	mine := make([]any, 0, len(records))
	for _, record := range records {
		items = append(items, omniChatMessageItem(record))
		if record.GetString("author") == sender {
			mine = append(mine, record.Id)
		}
	}
	if len(mine) == 0 {
		return items, nil
	}
	var woken []string
	if err := app.DB().Select("message").Distinct(true).From("mm_chat_wakes").Where(dbx.In("message", mine...)).AndWhere(dbx.NewExp("session != ''")).Column(&woken); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	hasWake := make(map[string]bool, len(woken))
	for _, id := range woken {
		hasWake[id] = true
	}
	for i, record := range records {
		if record.GetString("author") == sender && !hasWake[record.Id] && (record.GetString("digest_woken") == "" || record.GetString("digest_woken") == "null") {
			items[i]["held"] = true
			items[i]["held_reason"] = "Nenhuma sessão foi acordada; a mensagem está salva na conversa."
		}
	}
	return items, nil
}

func omniReadChatRecords(app core.App, channel, since string, limit int, viewer ...string) ([]*core.Record, *omniFailure) {
	filter, params := "channel = {:c}", dbx.Params{"c": channel}
	if len(viewer) > 0 {
		filter += omniHiddenRoomsFilter(app, viewer[0], params)
	}
	var page dbx.Expression
	if since != "" {
		bound, f := omniSinceFilter(app, since, filter, params, "mm_chat_messages")
		if f != nil {
			return nil, f
		}
		page = bound("mm_chat_messages")
	}
	if channel == omniChatChannel() {
		hidePrivate := dbx.NewExp("(room_id = '' OR room_id NOT IN (SELECT key FROM mm_projects WHERE private_owner != ''))")
		if page != nil {
			page = dbx.And(page, hidePrivate)
		} else {
			page = hidePrivate
		}
	}
	records, err := omniFindPage(app, "mm_chat_messages", filter, page, since == "", limit, params)
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if since == "" {
		slices.Reverse(records)
	}
	return records, nil
}

func omniToolChatMembers(s omniScope, args map[string]any) (any, *omniFailure) {
	now := time.Now()
	items := []map[string]any{}
	directory := omniChatDirectoryUsers(s.app)
	handles := omniChatHandleIndex(directory)
	sessionsByOwner := omniRecentSessionsByOwner(s.app, now)
	deviceLabels := omniPreloadDeviceLabels(s.app, sessionsByOwner)
	for _, user := range directory {
		// users has no display name column: the readable identity is the same
		// one the other collections denormalise.
		name := omniOwnerName(user)
		if name == "" {
			name = handles[user.Id]
		}
		sessions := []map[string]any{}
		online, appOnline := false, false
		for _, agent := range sessionsByOwner[user.Id] {
			if agent.GetBool("hidden") && user.Id != s.user.Id {
				continue
			}
			last := agent.GetDateTime("last_seen").Time()
			status := omniAgentStatus(agent, now)
			// online is about agents that can be woken: an idle Pi still can
			// be. The desktop app only ever sets app_online, on the plain
			// active window.
			if omniChatIsDesktop(agent) {
				appOnline = appOnline || now.Sub(last) <= omniActiveWindow
			} else {
				online = online || status != "recent"
			}
			deviceID := agent.GetString("device")
			sessions = append(sessions, omniForViewer(map[string]any{
				"device_id": deviceID, "device_label": omniSessionDeviceLabel(s.app, deviceLabels, deviceID),
				"session_id": agent.GetString("session_id"), "label": agent.GetString("label"),
				"project": agent.GetString("project"), "harness": agent.GetString("harness"),
				"note": agent.GetString("note"), "last_seen": omniStamp(last),
				"idle": agent.GetBool("idle"), "status": status,
				"branch": agent.GetString("branch"), "last_prompt": agent.GetString("last_prompt"),
				"last_prompt_at": omniLastPromptAt(agent),
				"cwd":            agent.GetString("cwd"), "status_since": omniStatusSince(agent),
			}, agent, s.user.Id))
		}
		// A person without an addressable handle is still a member of the team:
		// it is listed with handle "" and simply cannot be addressed.
		items = append(items, map[string]any{"handle": handles[user.Id], "name": name,
			"online": online, "app_online": appOnline, "sessions": sessions})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i]["handle"].(string) < items[j]["handle"].(string) })
	return map[string]any{"items": items}, nil
}

// --- agent inbox -------------------------------------------------------

// omniChatEntry is one inbox item with the instant it is sorted by.
type omniChatEntry struct {
	handled bool
	at      time.Time
	item    map[string]any
}

func omniChatMember(app core.App, message *core.Record, owner string) bool {
	if _, f := omniCurrentUser(app, owner); f != nil {
		return false
	}
	return omniChatChannelMember(message, owner)
}

func omniChatChannelMember(message *core.Record, owner string) bool {
	if privOwner, ok := omniPrivateRoomOwner(message.GetString("channel")); ok {
		return owner != "" && owner == privOwner
	}
	if message.GetString("channel") == omniChatChannel() {
		return true
	}
	return owner != "" && (message.GetString("member_a") == owner || message.GetString("member_b") == owner)
}

// omniChatInboxEntries returns the unacknowledged wakes of a session, already
// shaped as inbox items.
const omniLegacyChatRecipient = `session IN (SELECT session_id FROM mm_agents WHERE owner = {:o})`

func omniChatPersonWake(message, wake *core.Record) bool {
	return wake.GetString("recipient") != "" && message.GetString("channel") != omniChatChannel()
}

func omniChatInboxEntries(app core.App, agent *core.Record, elected func(string, dbx.Params) string, desktop bool, limit int, intake bool, page *omniInboxKey, person bool) ([]omniChatEntry, error) {
	out := []omniChatEntry{}
	owner, session := agent.GetString("owner"), agent.GetString("session_id")
	params := dbx.Params{"s": session, "o": owner, "now": omniDate(time.Now()), "channel": omniChatChannel(), "desktop": session}
	branches := []string{"recipient = '' AND session = {:s} AND explicit = true"}
	if !omniChatIsDesktop(agent) && !intake && elected == nil {
		mode, err := omniRouting(app)
		if err != nil {
			return nil, err
		}
		if mode != omniRoutingLegacy {
			branches[0] += " AND NOT (" + omniStampedPartsSQL("m.parts") + ")"
		}
	}

	if desktop || elected != nil {
		election := ""
		if !desktop {
			election = " AND " + strings.NewReplacer("&&", "AND", "||", "OR").Replace(elected("m.project", params))
			branches = append(branches, "recipient = '' AND session = {:s} AND digest = true")
		}
		recipient := "recipient = {:o}"
		if !desktop {
			// A mention reaches the session it was bound to, or one of the
			// project; one without a project stays a notice in the app.
			recipient += " AND m.channel = {:channel}"
			if omniStrictAddressing() {
				recipient += " AND m.project NOT IN ('', 'unscoped') AND (session = '' OR session = {:s})"
			}
		}
		branches = append(branches, recipient+election,
			"recipient = '' AND explicit = false AND digest = false AND "+omniLegacyChatRecipient+election)
	}
	if person {
		omniPersonPresenceParams(params, time.Now())
		branches = append(branches, "recipient = {:o} AND m.channel != {:channel} AND "+omniPersonWinnerSQL("mm_chat_messages", "m", "chat", "mm_chat_wakes.id", "{:o}")+" = {:s}")
	}
	read := func(address, order string, handled bool) error {
		state := "acked_at = ''"
		if handled {
			state = "handled_at != ''"
		}
		if desktop {
			state += " AND " + omniDesktopStatePredicate("mm_chat_wakes", handled)
		}
		if intake {
			state += " AND (mm_chat_wakes.digest = true OR " + omniIntakeMemberFilter("m.author") + ")"
		}
		state += page.predicate("mm_chat_wakes.created", "mm_chat_wakes.id", "chat", params)
		var wakes []*core.Record
		// Match the message audience before limiting each disjoint address branch.
		err := app.RecordQuery("mm_chat_wakes").
			Join("INNER JOIN", "mm_chat_messages m", dbx.NewExp("m.id = mm_chat_wakes.message")).
			Where(dbx.NewExp("("+address+") AND "+state+" AND (m.expires_at > {:now} OR (mm_chat_wakes.recipient != '' AND m.channel != {:channel} AND mm_chat_wakes.acked_at = '')) AND (m.channel = {:channel} OR m.member_a = {:o} OR m.member_b = {:o})", params)).
			OrderBy(order, "mm_chat_wakes.id ASC").Limit(int64(limit)).All(&wakes)
		if err != nil {
			return err
		}
		for _, wake := range wakes {
			message, err := app.FindRecordById("mm_chat_messages", wake.GetString("message"))
			if err != nil {
				return err
			}
			item := omniInboxHandling(omniChatMessageItem(message), wake)
			if handler := omniArgString(item, "handled_by_session"); handler != "" && omniVisibleRequestSession(app, handler, owner) == "" {
				delete(item, "handled_by_session")
			}

			item["kind"], item["id"], item["message_id"] = "chat", wake.Id, message.Id
			item["reply_ref"] = "chat:" + message.Id
			omniV7DeliveryProjection(item, message)
			omniWithSelf(item, message.GetString("author"), owner)
			item["explicit"] = wake.GetBool("explicit")
			switch {
			case wake.GetBool("digest"):
				omniInboxDestination(item, "channel", "#"+message.GetString("channel"), message.GetString("project"), true)
				if !omniChatIsDesktop(agent) && omniStrictAddressing() {
					// A followed task's channel traffic is a short status
					// line in the session, never the whole post.
					omniStatusLine(item)
				}
			case wake.GetString("recipient") != "" || !wake.GetBool("explicit"):
				omniInboxDestination(item, "actor", omniAddress("actor", owner), message.GetString("project"), true)
			default:
				omniInboxDestination(item, "session", session, message.GetString("project"), false)
			}
			if wake.GetBool("digest") || !wake.GetBool("explicit") && wake.GetString("recipient") != "" {
				item["chat_kind"] = "channel"
			}
			if desktop && wake.GetString("recipient") != "" {
				// The app shows a notice; the agent session has the text.
				omniDesktopNotice(app, item, wake.GetString("session"))
			}
			if !omniChatIsDesktop(agent) && message.GetString("channel") != omniChatChannel() {
				if err := omniPersonWakeProjection(app, item, message, owner, session); err != nil {
					return err
				}
			}
			at := wake.GetDateTime("created").Time()
			if handled {
				at = wake.GetDateTime("handled_at").Time()
			}
			item["created_at"] = omniStamp(at)
			delete(item, "request_id")
			out = append(out, omniChatEntry{at: at, item: item, handled: handled})
		}
		return nil
	}
	for _, address := range branches {
		if err := read(address, "mm_chat_wakes.created ASC", false); err != nil {
			return nil, err
		}
		if desktop {
			if err := read(address, "mm_chat_wakes.handled_at DESC", true); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func omniChatWakeAddressed(app core.App, r, agent *core.Record) bool {
	if omniChatIsDesktop(agent) && !agent.GetBool("desktop_ack_notifies") && (r.GetBool("digest") || r.GetString("recipient") != "") {
		return false
	}
	if recipient := r.GetString("recipient"); recipient != "" {
		if recipient != agent.GetString("owner") {
			return false
		}
	} else if r.GetString("session") != agent.GetString("session_id") {
		if r.GetBool("explicit") || r.GetBool("digest") {
			return false
		}
		original, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": r.GetString("session")})
		if err != nil || original.GetString("owner") != agent.GetString("owner") {
			return false
		}
	}
	message, err := app.FindRecordById("mm_chat_messages", r.GetString("message"))
	if err != nil || !omniChatChannelMember(message, agent.GetString("owner")) {
		return false
	}
	if omniChatIsDesktop(agent) || r.GetBool("explicit") && r.GetString("recipient") == "" || r.GetBool("digest") && r.GetString("session") == agent.GetString("session_id") {
		return true
	}
	if omniChatPersonWake(message, r) {
		now := time.Now()
		owner := agent.GetString("owner")
		winner, err := omniFindPersonSession(app, message, owner, "chat", r.Id, now)
		return err == nil && winner != nil && winner.Id == agent.Id && omniLegacyPersonReceiptAllowed(app, "chat", r.Id, owner, agent.GetString("session_id"), now)
	}
	if agent.GetBool("hidden") {
		return false
	}
	mode, err := omniRouting(app)
	return err == nil && (mode == omniRoutingLegacy || mode == omniRoutingV7 && omniLegacyFallback(app, agent, message.GetString("project"), time.Now()))
}

// --- web route ---------------------------------------------------------

// Check the shared post quota before multipart parsing can read or spill files.
func omniChatCheckRate(app core.App, userID string) *omniFailure {
	recent, err := app.CountRecords("mm_chat_messages", dbx.HashExp{"author": userID},
		dbx.NewExp("created >= {:since}", dbx.Params{"since": omniDate(time.Now().Add(-time.Minute))}))
	if err != nil {
		return omniFail("upstream_unavailable")
	}
	if recent >= omniChatPostsPerMin {
		return omniFail("rate_limited")
	}
	return nil
}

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
	if channel != omniChatChannel() && !omniChatHandlePattern.MatchString(channel) {
		return omniError(e, "invalid_request")
	}
	if replyTo != "" && !omniRecordID.MatchString(replyTo) {
		return omniError(e, "invalid_request")
	}
	payload, f := omniChatPostFiles(e.App, omniChatAuthor{user: user, kind: "human"}, channel, channel, body, "", replyTo, toSession, attachments, func(tx core.App) *omniFailure { return directoryCheckBrowserWrite(e, tx, user) })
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
	channels := []string{omniChatChannel()}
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
	err := app.RecordQuery("mm_chat_messages").Where(dbx.NewExp(`id IN (
  SELECT (SELECT id FROM mm_chat_messages WHERE channel = requested.value
    AND (room_id = '' OR room_id NOT IN (`+omniHiddenPrivateRoomsSQL("viewer")+`))
    ORDER BY created DESC, rowid DESC LIMIT 1)
  FROM json_each({:channels}) AS requested
 )`, dbx.Params{"channels": string(keys), "viewer": user.Id})).All(&latest)
	if err != nil {
		return nil, err
	}
	byChannel := make(map[string]*core.Record, len(latest))
	for _, r := range latest {
		byChannel[r.GetString("channel")] = r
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
		return at, map[string]any{"id": r.Id, "author_kind": r.GetString("author_kind"),
			"author_name": r.GetString("author_name"), "author_label": r.GetString("author_label"),
			"author_session": r.GetString("author_session"), "body": string(body),
			"body_placeholder": omniChatBodyIsPlaceholder(r), "created_at": at}
	}
	groupAt, groupLast := last(omniChatChannel())
	items := []map[string]any{{"channel": omniChatChannel(), "kind": "group", "handle": "", "name": companyName(),
		"last_message_at": groupAt, "last_message": groupLast}}
	dms := []map[string]any{}
	handles := omniChatHandleIndex(directory)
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
	filter := "(channel = {:group} || member_a = {:u} || member_b = {:u}) && (mentions ~ {:person} || mentions ~ {:agent})"
	params := dbx.Params{"group": omniChatChannel(), "u": user.Id,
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
			cursor, err := e.App.FindFirstRecordByFilter("mm_chat_messages", "("+filter+") && id = {:id}", lookup)
			if err != nil {
				return omniError(e, "not_found")
			}
			page = dbx.NewExp("([[mm_chat_messages.created]] < {:at} OR ([[mm_chat_messages.created]] = {:at} AND "+
				"mm_chat_messages.rowid < (SELECT rowid FROM {{mm_chat_messages}} WHERE id = {:id})))",
				dbx.Params{"at": cursor.GetString("created"), "id": cursor.Id})
		} else {
			at, _ := time.Parse(time.RFC3339, since)
			page = dbx.NewExp("[[mm_chat_messages.created]] < {:at}", dbx.Params{"at": omniDate(at)})
		}
	}
	records, err := omniFindPage(e.App, "mm_chat_messages", filter, page, true, limit+1, params)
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

// omniChatExpire drops messages past the 90 day TTL together with their wakes
// (the raw delete bypasses the cascade of the relation field).
const omniChatPendingSQL = `mm_chat_messages.channel != {:channel} AND EXISTS (
 SELECT 1 FROM mm_chat_wakes w WHERE w.message = mm_chat_messages.id AND w.recipient != '' AND w.acked_at = '')`

// A pending wake keeps its message past the TTL; the wake itself gives up at
// the person hold cutoff (omniChatExpirePendingWakes), never the message.
const omniChatExpirySQL = `(expires_at <= {:now} AND NOT (` + omniChatPendingSQL + `))`

// omniChatExpirePendingWakes drops person wakes held past the hold cutoff.
// The message keeps its own TTL in both participants' history.
func omniChatExpirePendingWakes(app core.App, now time.Time) {
	_, _ = app.DB().NewQuery(`DELETE FROM mm_chat_wakes WHERE recipient != '' AND acked_at = '' AND message IN (
 SELECT id FROM mm_chat_messages WHERE created <= {:hold_cutoff} AND channel != {:channel})`).Bind(dbx.Params{"hold_cutoff": omniDate(now.Add(-omniPersonMaxHold)), "channel": omniChatChannel()}).Execute()
}

func omniChatExpire(app core.App) {
	omniChatExpirePendingWakes(app, time.Now())
	// Messages carrying files go first, one by one: deleting the record is what
	// removes the stored files.
	omniChatExpireAttachments(app)
	now := time.Now()
	p := dbx.Params{"now": omniDate(now), "channel": omniChatChannel(), "hold_cutoff": omniDate(now.Add(-omniPersonMaxHold))}
	// Delete the messages first: deleting wakes first would erase the retention guard.

	// Text messages only: a row that still points at stored files is left for
	// the next pass of omniChatExpireAttachments instead of being dropped
	// behind the storage, which would orphan the files forever.
	_, _ = app.DB().NewQuery(`DELETE FROM mm_chat_messages WHERE ` + omniChatExpirySQL + `
  AND (attachments IS NULL OR attachments = '' OR attachments = '[]')`).Bind(p).Execute()
	_, _ = app.DB().NewQuery(`DELETE FROM mm_chat_wakes WHERE NOT EXISTS (SELECT 1 FROM mm_chat_messages m WHERE m.id = mm_chat_wakes.message)`).Execute()
}

// omniStatusLineRunes bounds the status line a following session gets for a
// channel post.
const omniStatusLineRunes = 160

func omniStatusLine(item map[string]any) {
	item["status_line"] = true
	body, _ := item["body"].(string)
	body = strings.Join(strings.Fields(body), " ")
	if runes := []rune(body); len(runes) > omniStatusLineRunes {
		body = string(runes[:omniStatusLineRunes]) + "…"
	}
	item["body"] = body
	delete(item, "parts")
	delete(item, "attachments")
}

// omniLivePersonalSession is the personal session identity session, while it
// still receives replies (omniDeadAgentSession).
func omniLivePersonalSession(app core.App, session string, now time.Time) *core.Record {
	if session == "" {
		return nil
	}
	a, err := app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}", dbx.Params{"s": session})
	if err != nil || !omniPersonalSessionRow(a) || omniDeadAgentSession(app, a, now) {
		return nil
	}
	return a
}
