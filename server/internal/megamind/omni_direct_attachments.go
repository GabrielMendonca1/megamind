package megamind

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

const omniDirectAttachmentTotal = 50 << 20

// Multipart sends use the same validation, authorization, idempotency and
// response as the send tool. The JSON args part has the tool's usual shape.
func omniAttachmentSendRoute(e *core.RequestEvent) error {
	user, device, f := omniDeviceUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	if user.GetString("role") == "readonly" {
		return omniError(e, "forbidden")
	}
	bucket := e.App.Store().GetOrSet("omni.direct.upload_rate", func() any { return &omniRateBucket{} }).(*omniRateBucket)
	if !bucket.rate(e, []string{user.Id}, []int{omniChatPostsPerMin}) {
		return omniError(e, "rate_limited")
	}
	if !omniChatIsMultipart(e) {
		// JSON goes only to the board: a person's post or reply.
		raw, err := io.ReadAll(e.Request.Body)
		if err != nil {
			return omniError(e, "invalid_request")
		}
		return boardSendRoute(e, user, device, raw, nil)
	}
	defer func() {
		if e.Request.MultipartForm != nil {
			_ = e.Request.MultipartForm.RemoveAll()
		}
	}()
	if err := e.Request.ParseMultipartForm(omniChatUploadMemory); err != nil {
		return omniError(e, "invalid_request")
	}
	var args map[string]any
	raw := e.Request.FormValue("args")
	if len(raw) > omniBodyLimit || json.Unmarshal([]byte(raw), &args) != nil || args == nil {
		return omniError(e, "invalid_request")
	}
	headers := e.Request.MultipartForm.File["attachments"]
	var total int64
	for _, header := range headers {
		total += header.Size
	}
	if len(headers) == 0 || total > omniDirectAttachmentTotal {
		return omniError(e, "invalid_request")
	}
	attachments, f := omniChatUploads(headers)
	if f != nil {
		return omniWriteError(e, f)
	}
	if boardAddress(omniArgString(args, "to")) {
		return boardSendRoute(e, user, device, []byte(raw), attachments)
	}
	if args["v7"] == nil && args["body"] == "" {
		names := make([]string, 0, len(attachments))
		for _, file := range attachments {
			names = append(names, file.name)
		}
		args["body"] = omniChatPlaceholderBody(names)
	}
	if omniCheckArgs("send", omniSendArgs, args) != nil {
		return omniError(e, "invalid_request")
	}
	out, f := deviceWork(omniScope{app: e.App, user: user, device: device}, func(work omniScope) (_ any, f *omniFailure) {
		in := sendInputOf(args)
		in.files = attachments
		if in.from, f = omniSession(work, omniArgString(args, "session_id")); f != nil {
			return nil, f
		}
		return omniSend(work, in, nil)
	})
	if f != nil {
		return omniWriteError(e, f)
	}
	return e.JSON(http.StatusOK, out)
}

func omniStoreDirectAttachments(r *core.Record, attachments []*omniChatAttachment) {
	if len(attachments) == 0 {
		return
	}
	files := make([]any, 0, len(attachments))
	meta := make([]omniChatAttachmentMeta, 0, len(attachments))
	for _, a := range attachments {
		files = append(files, a.file)
		meta = append(meta, omniChatAttachmentMeta{File: a.file.Name, Name: a.name, Size: a.size, Mime: a.mime})
	}
	r.Set("attachments", files)
	r.Set("attachments_meta", meta)
}

func omniDirectAttachmentItems(item map[string]any, r *core.Record) map[string]any {
	if attachments := omniChatAttachmentItems(r); len(attachments) != 0 {
		item["attachments"] = attachments
		item["expires_at"] = omniStamp(r.GetDateTime("expires_at").Time())
		item["body_placeholder"] = omniChatBodyIsPlaceholder(r)
	}
	return item
}

func omniDirectAttachmentRoute(kind string) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		user, f := omniChatReader(e)
		if f != nil {
			return omniWriteError(e, f)
		}
		id := e.Request.PathValue("id")
		if !omniRecordID.MatchString(id) {
			return omniError(e, "invalid_request")
		}
		r, err := itemFindKind(e.App, id, kind, itemNote)
		if err == nil && r.GetString("place") == boardPlace {
			// Files of the board: a task, a note or a reply, for who may see it.
			if !boardSees(e.App, r, user.Id) {
				return omniError(e, "not_found")
			}
			return omniServeAttachment(e, r)
		}
		if err == nil && r.GetString("kind") != kind {
			err = errItemNotFound
		}
		if err != nil || r.GetString("place") != "" {
			return omniError(e, "not_found")
		}
		if user.Id != r.GetString("from_person") && user.Id != r.GetString("to_person") {
			return omniError(e, "forbidden")
		}
		if !r.GetDateTime("expires_at").Time().After(time.Now()) {
			return omniError(e, "not_found")
		}
		return omniServeAttachment(e, r)
	}
}
