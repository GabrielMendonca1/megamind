package megamind

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
)

const omniUploadChunkLimit = 256 << 10

// omniUploadPart is one part of a file, as the caller sent it.
type omniUploadPart struct {
	id, name, mime, expected string
	size, offset             int
	chunk                    []byte
}

func omniReadUploadPart(a map[string]any) (p omniUploadPart, ok bool) {
	p.name = omniChatAttachmentName(omniArgString(a, "name"))
	if p.name == "" {
		return p, false
	}
	p.mime = omniChatAttachmentMime(omniArgString(a, "mime"), p.name)
	p.expected = strings.ToLower(omniArgString(a, "sha256"))
	digest, err := hex.DecodeString(p.expected)
	if err != nil || len(digest) != sha256.Size {
		return p, false
	}
	p.id, p.size, p.offset = omniArgString(a, "upload_id"), omniArgInt(a, "size", 0), omniArgInt(a, "offset", 0)
	p.chunk, err = base64.StdEncoding.Strict().DecodeString(omniArgString(a, "chunk_base64"))
	return p, err == nil && len(p.chunk) > 0 && len(p.chunk) <= omniUploadChunkLimit && p.offset+len(p.chunk) <= p.size && (p.id != "" || p.offset == 0)
}

func (p omniUploadPart) last() bool { return p.offset+len(p.chunk) == p.size }

// omniUploadScan is what the search for credentials says of a part.
type omniUploadScan struct{ unsafe, wrongSum bool }

// omniScanUpload searches a part for credentials before the transaction that
// stores it: the last part reads the whole file, up to 25 MB, and a company has
// one writer, so everybody would wait for it. What it read does not change:
// the parts of an upload are only added to.
func omniScanUpload(s omniScope, a map[string]any) omniScope {
	s.upload = nil
	p, ok := omniReadUploadPart(a)
	if !ok || s.app.IsTransactional() || omniCan(s, "attach", nil) != nil {
		return s
	}
	secrets := newOmniUploadScanner()
	scan := omniUploadScan{unsafe: secrets.matches(omniArgString(a, "name")) || secrets.matches(omniArgString(a, "mime")) || secrets.matches(p.expected)}
	// The overlap scan bounds per-chunk work; the final scan of the whole file
	// catches credentials longer than those bounds before publishing the upload.
	window, data := p.chunk, p.chunk
	if p.id != "" {
		row, f := omniOperatorUploadAt(s.app, p.id, s.user.Id, omniOperatorClient(s), p.offset)
		if f != nil {
			return s
		}
		if row.matches(p.name, p.mime, p.expected, p.size) {
			tail, err := omniOperatorUploadRange(s.app, p.id, max(0, p.offset-omniUploadSecretOverlap), p.offset)
			if err != nil {
				return s
			}
			window = append(tail, p.chunk...)
		}
		if p.last() {
			prefix, err := omniOperatorUploadRange(s.app, p.id, 0, p.offset)
			if err != nil {
				return s
			}
			data = append(prefix, p.chunk...)
		}
	}
	scan.unsafe = scan.unsafe || secrets.matches(string(window)) || p.last() && omniSecretText(string(data))
	scan.wrongSum = p.last() && fmt.Sprintf("%x", sha256.Sum256(data)) != p.expected
	s.upload = &scan
	return s
}

func omniOperatorUpload(s omniScope, a map[string]any) (any, *omniFailure) {
	if omniCan(s, "attach", nil) != nil {
		return nil, omniFail("forbidden")
	}
	p, ok := omniReadUploadPart(a)
	if !ok {
		return nil, omniFail("invalid_request")
	}
	id, actor, client := p.id, s.user.Id, omniOperatorClient(s)
	now := time.Now()
	if id == "" {
		if s.upload == nil {
			return nil, omniFail("upstream_unavailable")
		}
		if s.upload.unsafe {
			return nil, omniFail("secret_detected")
		}
		var quota struct{ Count, Total int }
		bind := dbx.Params{"actor": actor, "now": omniDate(now)}
		if err := s.app.DB().NewQuery(`SELECT count(*) AS count, coalesce(sum(size),0) AS total FROM mm_operator_uploads WHERE actor={:actor} AND expires_at>{:now}`).Bind(bind).One(&quota); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if quota.Count >= 20 || quota.Total+p.size > 2*omniDirectAttachmentTotal {
			return nil, omniFail("rate_limited")
		}
		id = omniOAuthSecret()
		if _, err := s.app.DB().Insert("mm_operator_uploads", dbx.Params{"id": id, "actor": actor, "client": client, "name": p.name, "mime": p.mime, "size": p.size, "sha256": p.expected, "received": 0, "complete": false, "expires_at": omniDate(now.Add(time.Hour))}).Execute(); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
	} else {
		row, f := omniOperatorUploadAt(s.app, id, actor, client, p.offset)
		if f != nil {
			return nil, f
		}
		if s.upload == nil { // it was not ready to take this part a moment ago
			return nil, omniFail("upstream_unavailable")
		}
		if s.upload.unsafe {
			if omniDiscardOperatorUpload(s.app, id) != nil {
				return nil, omniFail("upstream_unavailable")
			}
			return nil, omniFailCommit(omniFail("secret_detected"))
		}
		if !row.matches(p.name, p.mime, p.expected, p.size) {
			return nil, omniFail("invalid_request")
		}
	}
	if s.upload.wrongSum {
		return nil, omniFail("invalid_request")
	}
	received, complete := p.offset+len(p.chunk), p.last()
	out := map[string]any{"upload_id": id, "received": received, "complete": complete}
	update := dbx.Params{"received": received, "complete": complete}
	if complete {
		out["attachment_id"] = id
		update["expires_at"] = omniDate(now.Add(time.Hour))
	}
	if _, err := s.app.DB().Insert("mm_operator_upload_chunks", dbx.Params{"upload": id, "offset": p.offset, "data": p.chunk}).Execute(); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	if _, err := s.app.DB().Update("mm_operator_uploads", update, dbx.HashExp{"id": id}).Execute(); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	return out, nil
}

type omniOperatorStage struct {
	Name, Mime, Sha256 string
	Size, Received     int
	Complete           bool
}

func (r omniOperatorStage) matches(name, mime, expected string, size int) bool {
	return r.Name == name && r.Mime == mime && r.Sha256 == expected && r.Size == size
}

func omniOperatorUploadAt(app core.App, id, actor, client string, offset int) (omniOperatorStage, *omniFailure) {
	var row omniOperatorStage
	p := dbx.Params{"id": id, "actor": actor, "client": client, "now": omniDate(time.Now())}
	if err := app.DB().NewQuery(`SELECT name,mime,size,sha256,received,complete FROM mm_operator_uploads WHERE id={:id} AND actor={:actor} AND client={:client} AND expires_at>{:now}`).Bind(p).One(&row); err != nil {
		return row, omniFail("forbidden")
	}
	if row.Complete || row.Received != offset {
		return row, omniFail("conflict")
	}
	return row, nil
}

func omniDiscardOperatorUpload(app core.App, id string) error {
	if _, err := app.DB().Delete("mm_operator_upload_chunks", dbx.HashExp{"upload": id}).Execute(); err != nil {
		return err
	}
	_, err := app.DB().Delete("mm_operator_uploads", dbx.HashExp{"id": id}).Execute()
	return err
}

func omniOperatorUploadRange(app core.App, id string, start, end int) ([]byte, error) {
	p := dbx.Params{"id": id, "start": start, "end": end, "min": max(0, start-omniUploadChunkLimit)}
	rows, err := app.DB().NewQuery(`SELECT substr(data, max(1,{:start}-offset+1)) FROM mm_operator_upload_chunks
		WHERE upload={:id} AND offset >= {:min} AND offset < {:end} AND offset+length(data) > {:start} ORDER BY offset`).Bind(p).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := make([]byte, 0, end-start)
	for rows.Next() {
		var chunk []byte
		if err := rows.Scan(&chunk); err != nil {
			return nil, err
		}
		data = append(data, chunk...)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(data) != end-start {
		return nil, fmt.Errorf("staged upload length mismatch")
	}
	return data, nil
}

var omniOperatorAttachmentShape = omniList(1, omniChatMaxAttachments, func(v any) bool {
	m, _ := v.(map[string]any)
	return len(m) == 3 && omniText(1, 1000)(m["name"]) && omniText(1, 200)(m["mime"]) && omniText(1, omniBodyLimit)(m["data_base64"])
})

func omniOperatorAttachmentIDs(v any) bool {
	seen := map[string]bool{}
	return omniList(1, omniChatMaxAttachments, omniStringIs(func(id string) bool {
		again := seen[id]
		seen[id] = true
		return !again && omniOAuthValidSecret(id)
	}))(v)
}

func omniLoadOperatorAttachments(s omniScope, args map[string]any) ([]*omniChatAttachment, *omniFailure) {
	in, ids := omniArgStrings(args, "attachment_ids"), args["attachments"]
	if len(in) > 0 && ids != nil {
		return nil, omniFail("invalid_request")
	}
	files := []*omniChatAttachment{}
	total := 0
	taken := map[string]bool{}
	add := func(name, mime string, data []byte) *omniFailure {
		clean := omniChatAttachmentName(name)
		total += len(data)
		if clean == "" || len(data) == 0 || len(data) > omniChatAttachmentSize || total > omniDirectAttachmentTotal {
			return omniFail("invalid_request")
		}
		clean = omniChatUniqueName(clean, taken)
		file, err := filesystem.NewFileFromBytes(data, clean)
		if err != nil {
			return omniFail("invalid_request")
		}
		files = append(files, &omniChatAttachment{file: file, name: clean, mime: omniChatAttachmentMime(mime, clean), size: int64(len(data))})
		return nil
	}
	if inline, ok := ids.([]any); ok {
		for _, v := range inline {
			m := v.(map[string]any)
			data, err := base64.StdEncoding.Strict().DecodeString(omniArgString(m, "data_base64"))
			if err != nil {
				return nil, omniFail("invalid_request")
			}
			if f := add(omniArgString(m, "name"), omniArgString(m, "mime"), data); f != nil {
				return nil, f
			}
		}
	}
	for _, id := range in {
		var row struct {
			Name, Mime string
			Size       int
		}
		err := s.app.DB().NewQuery(`SELECT name,mime,size FROM mm_operator_uploads WHERE id={:id} AND actor={:a} AND client={:c} AND complete=1 AND expires_at>{:now}`).Bind(dbx.Params{"id": id, "a": s.user.Id, "c": omniOperatorClient(s), "now": omniDate(time.Now())}).One(&row)
		if err != nil {
			return nil, omniFail("forbidden")
		}
		if total+row.Size > omniDirectAttachmentTotal {
			return nil, omniFail("invalid_request")
		}
		data, err := omniOperatorUploadRange(s.app, id, 0, row.Size)
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		if f := add(row.Name, row.Mime, data); f != nil {
			return nil, f
		}
	}
	return files, nil
}

func omniCleanupUploads(app core.App) {
	err := app.RunInTransaction(func(tx core.App) error {
		p := dbx.Params{"now": omniDate(time.Now())}
		if _, err := tx.DB().NewQuery(`DELETE FROM mm_operator_upload_chunks WHERE upload IN (SELECT id FROM mm_operator_uploads WHERE expires_at<={:now})`).Bind(p).Execute(); err != nil {
			return err
		}
		_, err := tx.DB().NewQuery(`DELETE FROM mm_operator_uploads WHERE expires_at<={:now}`).Bind(p).Execute()
		return err
	})
	if err != nil {
		app.Logger().Warn("operator upload cleanup failed", "error", err)
	}
}
