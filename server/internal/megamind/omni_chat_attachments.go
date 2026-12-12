package megamind

import (
	"encoding/json"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
)

// Chat attachments: a message can carry files (images, audio, any file). The
// text path is unchanged — an older client that knows nothing about files keeps
// posting JSON and keeps reading messages whose `attachments` array is empty.
const (
	omniChatMaxAttachments = 10
	omniChatAttachmentSize = 25 << 20 // per file, enforced here and by the field
	// Whole multipart request: ten files plus the form overhead.
	omniChatUploadLimit = int64(omniChatMaxAttachments*omniChatAttachmentSize) + (1 << 20)
	// Files above this stay in a temp file instead of memory while the post is
	// validated.
	omniChatUploadMemory = 8 << 20
	omniChatFileNameMax  = 200
)

var omniChatMimePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.+-]*/[a-z0-9][a-z0-9.+_-]*$`)

// omniChatAttachment is one uploaded file plus the metadata the PB file field
// does not keep (original name and mime type).
type omniChatAttachment struct {
	file *filesystem.File
	name string
	mime string
	size int64
}

// omniChatAttachmentMeta is the stored attachments_meta row: `file` is the PB
// file name, `name` the original one the author uploaded.
type omniChatAttachmentMeta struct {
	File string `json:"file"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	Mime string `json:"mime"`
}

// omniChatIsMultipart reports a POST /api/omni/chat carrying files.
func omniChatIsMultipart(e *core.RequestEvent) bool {
	path := strings.TrimSuffix(e.Request.URL.Path, "/")
	if e.Request.Method != http.MethodPost || (path != companyAPIPrefix()+"/chat" && path != companyAPIPrefix()+"/send") {
		return false
	}
	kind, _, err := mime.ParseMediaType(e.Request.Header.Get("Content-Type"))
	return err == nil && kind == "multipart/form-data"
}

// omniChatAttachmentName is the original file name, reduced to a single path
// element: an upload never names a directory of its own.
func omniChatAttachmentName(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = raw[strings.LastIndexAny(raw, `/\`)+1:]
	if raw == "" || raw == "." || raw == ".." || !utf8.ValidString(raw) || utf8.RuneCountInString(raw) > omniChatFileNameMax {
		return ""
	}
	for _, r := range raw {
		if unicode.IsControl(r) {
			return ""
		}
	}
	return raw
}

// omniChatAttachmentMime keeps the type the uploader declared when it looks
// like a mime type, and falls back to the extension and then to the generic
// one. The stored type is uploader metadata, never derived from the bytes, so
// the download only honours it inline for the types of omniChatInlineMime and
// always answers with nosniff.
func omniChatAttachmentMime(declared, name string) string {
	kind, _, err := mime.ParseMediaType(strings.TrimSpace(declared))
	if err == nil && omniChatMimePattern.MatchString(kind) {
		return kind
	}
	if byExt := mime.TypeByExtension(filepath.Ext(name)); byExt != "" {
		if kind, _, err := mime.ParseMediaType(byExt); err == nil {
			return kind
		}
	}
	return "application/octet-stream"
}

// omniChatUploads turns the multipart files of a post into attachments,
// enforcing the count and per-file size limits.
func omniChatUploads(headers []*multipart.FileHeader) ([]*omniChatAttachment, *omniFailure) {
	if len(headers) > omniChatMaxAttachments {
		return nil, omniFail("invalid_request")
	}
	out := make([]*omniChatAttachment, 0, len(headers))
	taken := make(map[string]bool, len(headers))
	for _, header := range headers {
		if header.Size <= 0 || header.Size > omniChatAttachmentSize {
			return nil, omniFail("invalid_request")
		}
		name := omniChatAttachmentName(header.Filename)
		if name == "" {
			return nil, omniFail("invalid_request")
		}
		name = omniChatUniqueName(name, taken)
		file, err := filesystem.NewFileFromMultipart(header)
		if err != nil {
			return nil, omniFail("invalid_request")
		}
		out = append(out, &omniChatAttachment{file: file, name: name, size: header.Size,
			mime: omniChatAttachmentMime(header.Header.Get("Content-Type"), name)})
	}
	return out, nil
}

// omniChatUniqueName keeps every attachment of one message reachable by its
// own name: a repeated original name gets " (2)", " (3)"… before the extension.
func omniChatUniqueName(name string, taken map[string]bool) string {
	candidate := name
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 2; taken[candidate]; i++ {
		suffix := fmt.Sprintf(" (%d)", i)
		room := omniChatFileNameMax - len(suffix) - utf8.RuneCountInString(ext)
		if room < 1 {
			candidate = omniTruncateRunes(name, omniChatFileNameMax-len(suffix)) + suffix
		} else {
			candidate = omniTruncateRunes(stem, room) + suffix + ext
		}

	}
	taken[candidate] = true
	return candidate
}

// omniChatStoredAttachments reads attachments_meta back.
func omniChatStoredAttachments(r *core.Record) []omniChatAttachmentMeta {
	raw, err := json.Marshal(r.Get("attachments_meta"))
	if err != nil {
		return nil
	}
	var out []omniChatAttachmentMeta
	_ = json.Unmarshal(raw, &out)
	return out
}

// omniChatPlaceholderBody is the body stored for an attachment-only post, so a
// client that knows nothing about files (and every notification) still shows
// something. A read reports it as body_placeholder: true.
func omniChatPlaceholderBody(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return "\U0001F4CE " + names[0]
	default:
		return fmt.Sprintf("\U0001F4CE %d arquivos", len(names))
	}
}

// omniChatBodyIsPlaceholder reports a body this server generated from the
// attachment names rather than one the author typed.
func omniChatBodyIsPlaceholder(r *core.Record) bool {
	stored := omniChatStoredAttachments(r)
	if len(stored) == 0 {
		return false
	}
	names := make([]string, 0, len(stored))
	for _, meta := range stored {
		names = append(names, meta.Name)
	}
	return r.GetString("body") == omniChatPlaceholderBody(names)
}

// omniChatAttachmentItems is the public metadata of a message: always an array,
// so a client detects support by its presence.
func omniChatAttachmentItems(r *core.Record) []map[string]any {
	out := []map[string]any{}
	for _, meta := range omniChatStoredAttachments(r) {
		out = append(out, map[string]any{"name": meta.Name, "size": meta.Size, "mime": meta.Mime})
	}
	return out
}

// omniChatCanRead applies the read rule of mm_chat_messages in Go: the group
// channel is open to every partner, a DM only to its two sides.
func omniChatCanRead(message *core.Record, userID string) bool {
	if message.GetString("channel") == omniChatChannel() {
		return true
	}
	return userID != "" && (message.GetString("member_a") == userID || message.GetString("member_b") == userID)
}

// GET /api/omni/chat/{message_id}/attachments/{name} — the file of a message
// the caller may read. Both principals of the chat are accepted: a PB user
// (browser) and a device credential (agent).
func omniChatAttachmentRoute(e *core.RequestEvent) error {
	user, f := omniChatReader(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	id := e.Request.PathValue("message_id")
	if !omniRecordID.MatchString(id) {
		return omniError(e, "invalid_request")
	}
	message, err := e.App.FindRecordById("mm_chat_messages", id)
	if err != nil {
		return omniError(e, "not_found")
	}
	if !omniChatMessageVisible(e.App, message, user.Id) {
		return omniError(e, "forbidden")
	}
	if omniExpired(message, "expires_at") {
		var pending bool
		err := e.App.DB().NewQuery(`SELECT EXISTS (SELECT 1 FROM mm_chat_wakes
    WHERE message = {:id} AND recipient = {:owner} AND acked_at = '' AND delivered_at = '')`).
			Bind(dbx.Params{"id": id, "owner": user.Id}).Row(&pending)
		if err != nil {
			return omniError(e, "upstream_unavailable")
		}
		if message.GetString("channel") == omniChatChannel() || !pending || !message.GetDateTime("created").Time().After(time.Now().Add(-omniPersonMaxHold)) {
			return omniError(e, "not_found")
		}
	}
	return omniServeAttachment(e, message)
}

func omniServeAttachment(e *core.RequestEvent, message *core.Record) error {
	requested := e.Request.PathValue("name")
	var found *omniChatAttachmentMeta
	for _, meta := range omniChatStoredAttachments(message) {
		if meta.Name == requested || meta.File == requested {
			found = &meta
			break
		}
	}
	if found == nil {
		return omniError(e, "not_found")
	}
	fsys, err := e.App.NewFilesystem()
	if err != nil {
		return omniError(e, "upstream_unavailable")
	}
	defer fsys.Close()
	// Headers before Serve: PB only fills the ones still missing, and its own
	// Content-Disposition is built by raw concatenation of the file name.
	header := e.Response.Header()
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	header.Add("Vary", "Authorization")
	if omniChatInlineMime(found.Mime) {
		header.Set("Content-Type", found.Mime)
		header.Set("Content-Disposition", omniChatDisposition("inline", found.Name))
	} else {
		// Anything a browser could execute in our origin (html, svg, …) is a
		// download of opaque bytes.
		header.Set("Content-Type", "application/octet-stream")
		header.Set("Content-Disposition", omniChatDisposition("attachment", found.Name))
	}
	if err := fsys.Serve(e.Response, e.Request, message.BaseFilesPath()+"/"+found.File, found.Name); err != nil {
		return omniError(e, "not_found")
	}
	return nil
}

// omniChatInlineMime whitelists the stored types a browser may render in place:
// images except SVG (a script document), audio, video and PDF.
func omniChatInlineMime(stored string) bool {
	kind, _, err := mime.ParseMediaType(stored)
	if err != nil {
		return false
	}
	switch {
	case kind == "image/svg+xml", kind == "image/svg":
		return false
	case kind == "application/pdf":
		return true
	default:
		major, _, _ := strings.Cut(kind, "/")
		return major == "image" || major == "audio" || major == "video"
	}
}

// omniChatDisposition is a Content-Disposition whose file name is quoted, and
// additionally RFC 5987 encoded when it is not plain ASCII.
func omniChatDisposition(disposition, name string) string {
	ascii := strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII || r < 0x20 || r == '"' || r == '\\' || r == 0x7f {
			return '_'
		}
		return r
	}, name)
	if ascii == "" {
		ascii = "arquivo"
	}
	formatted := mime.FormatMediaType(disposition, map[string]string{"filename": ascii})
	if formatted == "" { // unformattable parameter: fall back to the bare disposition
		return disposition
	}
	if ascii != name {
		// filename* carries the original name for clients that understand it.
		formatted += "; filename*=UTF-8''" + omniChatEncodeName(name)
	}
	return formatted
}

// omniChatEncodeName percent-encodes a file name for the filename* parameter.
func omniChatEncodeName(name string) string {
	var b strings.Builder
	for _, raw := range []byte(name) {
		if (raw >= 'a' && raw <= 'z') || (raw >= 'A' && raw <= 'Z') || (raw >= '0' && raw <= '9') ||
			strings.IndexByte("!#$&+-.^_`|~", raw) >= 0 {
			b.WriteByte(raw)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", raw)
	}
	return b.String()
}

// omniChatReader authenticates a chat read: a PB browser token or an agent
// device credential, both resolved to the PB user the read rule is about.
func omniChatReader(e *core.RequestEvent) (*core.Record, *omniFailure) {
	if user, _, f := omniDeviceUser(e); f == nil {
		return user, nil
	}
	return omniBrowserUser(e)
}

// omniChatWithFilesFilter selects the messages that actually carry files. An
// empty file field is stored as the JSON array "[]", and a filter comparing it
// to an empty string matched every text message too, so the length decides.
const omniChatWithFilesFilter = "attachments:length > 0"

// omniChatExpireBatch is a variable only so a test can prove the sweep drains
// more than one page.
var omniChatExpireBatch = 200

// omniChatExpireAttachments deletes the expired messages that carry files
// through the record API, so their stored files go with them; the plain text
// messages are still swept by the bulk delete of omniChatExpire. It drains
// every batch, so a day with more than one page of files is fully cleaned and
// the bulk delete that follows never orphans a stored file.
func omniChatExpireAttachments(app core.App) {
	batch := omniChatExpireBatch
	now := time.Now()
	for {
		var expired []*core.Record
		err := app.RecordQuery("mm_chat_messages").Where(dbx.NewExp("json_array_length(attachments) > 0 AND "+omniChatExpirySQL, dbx.Params{"now": omniDate(now), "channel": omniChatChannel(), "hold_cutoff": omniDate(now.Add(-omniPersonMaxHold))})).OrderBy("expires_at").Limit(int64(batch)).All(&expired)
		if err != nil || len(expired) == 0 {
			return
		}
		deleted := 0
		for _, message := range expired {
			if err := app.Delete(message); err != nil {
				app.Logger().Warn("omni chat attachment expiry failed", "message", message.Id, "error", err.Error())
				continue
			}
			deleted++
		}
		// Nothing moved: the next page would be the same records.
		if deleted == 0 || len(expired) < batch {
			return
		}
	}
}
