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

func omniOperatorUpload(s omniScope, a map[string]any) (any, *omniFailure) {
	if omniCan(s, "attach", nil) != nil {
		return nil, omniFail("forbidden")
	}
	name := omniChatAttachmentName(omniArgString(a, "name"))
	if name == "" {
		return nil, omniFail("invalid_request")
	}
	mime := omniChatAttachmentMime(omniArgString(a, "mime"), name)
	expected := strings.ToLower(omniArgString(a, "sha256"))
	digest, err := hex.DecodeString(expected)
	chunk, decodeErr := base64.StdEncoding.Strict().DecodeString(omniArgString(a, "chunk_base64"))
	size, offset := omniArgInt(a, "size", 0), omniArgInt(a, "offset", 0)
	if err != nil || len(digest) != sha256.Size || decodeErr != nil || len(chunk) == 0 || len(chunk) > omniUploadChunkLimit || offset+len(chunk) > size {
		return nil, omniFail("invalid_request")
	}
	id, actor, client := omniArgString(a, "upload_id"), s.user.Id, omniOperatorClient(s)
	if id == "" && offset != 0 {
		return nil, omniFail("invalid_request")
	}
	secrets := newOmniUploadScanner()
	unsafe := secrets.matches(omniArgString(a, "name")) || secrets.matches(omniArgString(a, "mime")) || secrets.matches(expected)
	if id == "" {
		unsafe = unsafe || secrets.matches(string(chunk))
	}
	complete := offset+len(chunk) == size
	checksumOK := true
	var preflightErr error
	if id != "" {
		row, f := omniOperatorUploadAt(s.app, id, actor, client, offset)
		if f != nil {
			return nil, f
		}
		if !unsafe && !row.matches(name, mime, expected, size) {
			unsafe = secrets.matches(string(chunk)) // preserve rejection precedence for malformed appends
		}
		if !unsafe && row.matches(name, mime, expected, size) {
			var tail []byte
			tail, preflightErr = omniOperatorUploadTail(s.app, id, offset)
			if preflightErr == nil {
				unsafe = secrets.matches(string(append(tail, chunk...)))
			}
		}
	}
	if complete && !unsafe && preflightErr == nil {
		data := chunk
		if id != "" {
			var prefix []byte
			prefix, preflightErr = omniOperatorUploadRange(s.app, id, 0, offset)
			data = append(prefix, chunk...)
		}
		if preflightErr == nil {
			// The overlap scan bounds per-chunk work; the final scan catches
			// credentials longer than those bounds before publishing the upload.
			unsafe = omniSecretText(string(data))
			checksumOK = fmt.Sprintf("%x", sha256.Sum256(data)) == expected
		}
	}
	var out map[string]any
	var rejected bool
	err = s.app.RunInTransaction(func(tx core.App) error {
		scoped := s
		scoped.app = tx
		if omniCan(scoped, "attach", nil) != nil {
			return omniFail("forbidden")
		}
		now := time.Now()
		if id == "" {
			if unsafe {
				return omniFail("secret_detected")
			}
			var quota struct{ Count, Total int }
			p := dbx.Params{"actor": actor, "now": omniDate(now)}
			if err := tx.DB().NewQuery(`SELECT count(*) AS count, coalesce(sum(size),0) AS total FROM mm_operator_uploads WHERE actor={:actor} AND expires_at>{:now}`).Bind(p).One(&quota); err != nil {
				return err
			}
			if quota.Count >= 20 || quota.Total+size > 2*omniDirectAttachmentTotal {
				return omniFail("rate_limited")
			}
			id = omniOAuthSecret()
			_, err := tx.DB().Insert("mm_operator_uploads", dbx.Params{"id": id, "actor": actor, "client": client, "name": name, "mime": mime, "size": size, "sha256": expected, "received": 0, "complete": false, "expires_at": omniDate(now.Add(time.Hour))}).Execute()
			if err != nil {
				return err
			}
		} else {
			// Staged chunks are append-only for this ID. Recheck ownership,
			// expiry and the offset before using the out-of-transaction scan.
			row, f := omniOperatorUploadAt(tx, id, actor, client, offset)
			if f != nil {
				return f
			}
			if unsafe {
				rejected = true
				return omniDiscardOperatorUpload(tx, id)
			}
			if !row.matches(name, mime, expected, size) {
				return omniFail("invalid_request")
			}
		}
		if preflightErr != nil {
			return preflightErr
		}
		if complete && !checksumOK {
			return omniFail("invalid_request")
		}
		if _, err := tx.DB().Insert("mm_operator_upload_chunks", dbx.Params{"upload": id, "offset": offset, "data": chunk}).Execute(); err != nil {
			return err
		}
		received := offset + len(chunk)
		out = map[string]any{"upload_id": id, "received": received, "complete": complete}
		update := dbx.Params{"received": received, "complete": complete}
		if complete {
			out["attachment_id"] = id
			update["expires_at"] = omniDate(now.Add(time.Hour))
		}
		_, err := tx.DB().Update("mm_operator_uploads", update, dbx.HashExp{"id": id}).Execute()
		return err
	})
	if err != nil {
		return nil, omniCommandError(err)
	}
	if rejected {
		return nil, omniFailCommit(omniFail("secret_detected"))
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

func omniOperatorUploadTail(app core.App, id string, offset int) ([]byte, error) {
	return omniOperatorUploadRange(app, id, max(0, offset-omniUploadSecretOverlap), offset)
}

func omniDiscardOperatorUpload(app core.App, id string) error {
	if _, err := app.DB().Delete("mm_operator_upload_chunks", dbx.HashExp{"upload": id}).Execute(); err != nil {
		return err
	}
	_, err := app.DB().Delete("mm_operator_uploads", dbx.HashExp{"id": id}).Execute()
	return err
}

func omniOperatorUploadBytes(app core.App, id string, size int) ([]byte, error) {
	return omniOperatorUploadRange(app, id, 0, size)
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

func omniOperatorAttachmentShape(v any) bool {
	a, ok := v.([]any)
	if !ok || len(a) == 0 || len(a) > omniChatMaxAttachments {
		return false
	}
	for _, v := range a {
		m, ok := v.(map[string]any)
		if !ok || len(m) != 3 || !omniText(1, 1000)(m["name"]) || !omniText(1, 200)(m["mime"]) || !omniText(1, omniBodyLimit)(m["data_base64"]) {
			return false
		}
	}
	return true
}

func omniOperatorAttachmentIDs(v any) bool {
	a, ok := v.([]any)
	if !ok || len(a) == 0 || len(a) > omniChatMaxAttachments {
		return false
	}
	seen := map[string]bool{}
	for _, v := range a {
		id, ok := v.(string)
		if !ok || !omniOAuthValidSecret(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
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
		data, err := omniOperatorUploadBytes(s.app, id, row.Size)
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
