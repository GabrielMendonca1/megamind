package megamind

import (
	"encoding/json"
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
		return omniError(e, "invalid_request")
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
	if args["v7"] == nil && args["body"] == "" {
		names := make([]string, 0, len(attachments))
		for _, file := range attachments {
			names = append(names, file.name)
		}
		args["body"] = omniChatPlaceholderBody(names)
	}
	if !omniValidateArgs("send", args) {
		return omniError(e, "invalid_request")
	}
	out, f := directoryDeviceWork(omniScope{app: e.App, user: user, device: device}, func(work omniScope) (any, *omniFailure) { return omniToolSendFiles(work, args, attachments) })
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
		r, err := itemFindKind(e.App, id, kind)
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
