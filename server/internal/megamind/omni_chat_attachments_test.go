//go:build testing

package megamind_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/stretchr/testify/require"
)

type omniUploadFile struct {
	field string
	name  string
	mime  string
	data  []byte
}

// omniMultipart posts a multipart/form-data body to one of the Omni routes.
func (a *omniTestAPI) multipart(t *testing.T, path, token string, fields map[string]string, files []omniUploadFile) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for name, value := range fields {
		require.NoError(t, writer.WriteField(name, value))
	}
	for _, file := range files {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, file.field, file.name))
		if file.mime != "" {
			header.Set("Content-Type", file.mime)
		}
		part, err := writer.CreatePart(header)
		require.NoError(t, err)
		_, err = part.Write(file.data)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	req := httptest.NewRequest("POST", "https://mainframe.example"+path, bytes.NewReader(buf.Bytes()))
	req.RemoteAddr = "192.0.2.10:1234"
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	return rec
}

// omniLastMessage reads the newest message of a channel through the MCP read
// tool, which is the shape clients see.
func omniLastChatItem(t *testing.T, a *omniTestAPI, credential, session, channel string) map[string]any {
	t.Helper()
	payload := a.tool(t, credential, "chat_read", map[string]any{"session_id": session, "channel": channel})
	items := payload["items"].([]any)
	require.NotEmpty(t, items)
	return items[len(items)-1].(map[string]any)
}

// TestOmniChatAttachmentsPost covers the multipart branch of POST /api/omni/chat:
// a post with body and file, a post that is only a file, the JSON path left
// untouched and the count/size limits.
func TestOmniChatAttachmentsPost(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	a.tool(t, credential, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})

	// Body plus attachment.
	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token,
		map[string]string{"channel": "omni", "body": "o print do erro"},
		[]omniUploadFile{{field: "attachments", name: "erro.png", mime: "image/png", data: []byte("fake-png-bytes")}}), 200)
	require.NotEmpty(t, posted["message_id"])

	item := omniLastChatItem(t, a, credential, sessionOne, "omni")
	require.Equal(t, "o print do erro", item["body"])
	attachments := item["attachments"].([]any)
	require.Len(t, attachments, 1)
	first := attachments[0].(map[string]any)
	require.Equal(t, "erro.png", first["name"])
	require.Equal(t, "image/png", first["mime"])
	require.Equal(t, float64(len("fake-png-bytes")), first["size"])

	require.Equal(t, false, item["body_placeholder"])

	// An attachment is content of its own: the body may be empty, and the
	// server stores a placeholder so an old client still shows something.
	omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni"},
		[]omniUploadFile{{field: "attachments", name: "nota.m4a", mime: "audio/mp4", data: []byte("fake-audio")}}), 200)
	audio := omniLastChatItem(t, a, credential, sessionOne, "omni")
	require.Equal(t, "\U0001F4CE nota.m4a", audio["body"])
	require.Equal(t, true, audio["body_placeholder"])
	require.Len(t, audio["attachments"].([]any), 1)

	// Neither body nor attachment is not a message.
	omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni"}, nil), 400)

	// The JSON path is unchanged, and always carries the (empty) array.
	omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni", "body": "sem anexo"}), 200)
	text := omniLastChatItem(t, a, credential, sessionOne, "omni")
	require.Equal(t, "sem anexo", text["body"])
	require.Equal(t, []any{}, text["attachments"])
	require.Equal(t, false, text["body_placeholder"])

	// More than ten files.
	many := make([]omniUploadFile, 0, 11)
	for i := range 11 {
		many = append(many, omniUploadFile{field: "attachments", name: fmt.Sprintf("f%d.txt", i), mime: "text/plain", data: []byte("x")})
	}
	omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni", "body": "demais"}, many), 400)

	// A single file above 25 MiB.
	omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni", "body": "grande"},
		[]omniUploadFile{{field: "attachments", name: "big.bin", mime: "application/octet-stream", data: bytes.Repeat([]byte("a"), (25<<20)+1)}}), 400)
}

// TestOmniChatAttachmentDownload covers the download route: the author and the
// other side of a DM may read the file, a partner outside the DM may not, and
// the expiry sweep removes the stored files with the message.
func TestOmniChatAttachmentDownload(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	a.tool(t, credential, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	_, enzoToken, enzoDevice := omniChatPartner(t, a, "enzo-files@example.com", "enzo", "Enzo laptop")
	outsider, err := beszelTests.CreateUserWithRole(a.app, "fora@example.com", "password123", "user")
	require.NoError(t, err)
	outsiderToken, err := outsider.NewAuthToken()
	require.NoError(t, err)

	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token,
		map[string]string{"channel": "enzo", "body": "contrato assinado"},
		[]omniUploadFile{{field: "attachments", name: "contrato.pdf", mime: "application/pdf", data: []byte("%PDF-fake")}}), 200)
	id := posted["message_id"].(string)
	path := "/api/omni/chat/" + id + "/attachments/contrato.pdf"

	// The author and the other side of the DM read the file.
	for _, token := range []string{a.token, enzoToken} {
		res := a.request("GET", path, token, nil)
		require.Equal(t, 200, res.Code, res.Body.String())
		require.Equal(t, "%PDF-fake", res.Body.String())
		require.Equal(t, "application/pdf", res.Header().Get("Content-Type"))
	}
	// An agent credential of the author reads it too.
	require.Equal(t, 200, a.request("GET", path, credential, nil).Code)
	// A partner outside the DM does not.
	require.Equal(t, 403, a.request("GET", path, outsiderToken, nil).Code)
	// Nor does an unauthenticated caller.
	require.Equal(t, 401, a.request("GET", path, "", nil).Code)
	// An unknown file name of a readable message is a 404.
	require.Equal(t, 404, a.request("GET", "/api/omni/chat/"+id+"/attachments/outro.pdf", a.token, nil).Code)

	// Expired pending files remain available only to the recipient, then
	// expire normally once the recipient has taken the item.
	message, err := a.app.FindRecordById("mm_chat_messages", id)
	require.NoError(t, err)
	stored := message.GetStringSlice("attachments")
	require.Len(t, stored, 1)
	fsys, err := a.app.NewFilesystem()
	require.NoError(t, err)
	exists, err := fsys.Exists(message.BaseFilesPath() + "/" + stored[0])
	require.NoError(t, err)
	require.True(t, exists)
	require.NoError(t, fsys.Close())

	message.Set("expires_at", time.Now().Add(-time.Hour))
	require.NoError(t, a.app.Save(message))
	megamind.OmniExpireForTest(a.app)
	require.Equal(t, 404, a.request("GET", path, a.token, nil).Code)
	require.Equal(t, 200, a.request("GET", path, enzoToken, nil).Code)
	omniHello(t, a, enzoDevice, map[string]any{"session_id": sessionTwo, "label": "Recipient", "inbox_pin": true})
	batch := a.tool(t, enzoDevice, "read", map[string]any{"session_id": sessionTwo, "cursor": ""})
	require.Len(t, batch["items"], 1)
	a.tool(t, enzoDevice, "acknowledge", map[string]any{"session_id": sessionTwo, "cursor": batch["cursor"]})
	_, err = a.app.DB().NewQuery("UPDATE mm_chat_messages SET expires_at = '2000-01-01 00:00:00.000Z' WHERE id = {:id}").Bind(map[string]any{"id": id}).Execute()
	require.NoError(t, err)
	require.Equal(t, 404, a.request("GET", path, enzoToken, nil).Code, "expired delivered files are unavailable even before the sweep")
	megamind.OmniExpireForTest(a.app)

	_, err = a.app.FindRecordById("mm_chat_messages", id)
	require.Error(t, err)
	// PB deletes the storage prefix of a deleted record in the background.
	require.Eventually(t, func() bool {
		fsys, err := a.app.NewFilesystem()
		if err != nil {
			return false
		}
		defer fsys.Close()
		exists, err := fsys.Exists(message.BaseFilesPath() + "/" + stored[0])
		return err == nil && !exists
	}, 5*time.Second, 20*time.Millisecond)
}

// The group channel is readable by every partner, including a readonly one.
func TestOmniChatAttachmentGroupReadable(t *testing.T) {
	a := newOmniTestAPI(t)
	reader, err := beszelTests.CreateUserWithRole(a.app, "leitor@example.com", "password123", "readonly")
	require.NoError(t, err)
	readerToken, err := reader.NewAuthToken()
	require.NoError(t, err)
	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token,
		map[string]string{"channel": "omni", "body": "diagrama"},
		[]omniUploadFile{{field: "attachments", name: "diagrama.svg", mime: "image/svg+xml", data: []byte("<svg/>")}}), 200)
	res := a.request("GET", "/api/omni/chat/"+posted["message_id"].(string)+"/attachments/diagrama.svg", readerToken, nil)
	require.Equal(t, 200, res.Code, res.Body.String())
	require.Equal(t, "nosniff", res.Header().Get("X-Content-Type-Options"))
}

// A file name that tries to climb out of the record directory is rejected, and
// the stored mime falls back to the generic type when none is declared.
func TestOmniChatAttachmentNameAndMime(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	a.tool(t, credential, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni", "body": "path"},
		[]omniUploadFile{{field: "attachments", name: "..", data: []byte("x")}}), 400)

	omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni", "body": "sem mime"},
		[]omniUploadFile{{field: "attachments", name: "notas", data: []byte("x")}}), 200)
	item := omniLastChatItem(t, a, credential, sessionOne, "omni")
	require.Equal(t, "application/octet-stream", item["attachments"].([]any)[0].(map[string]any)["mime"])

	// A directory in the uploaded name only keeps the file element.
	omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni", "body": "nested"},
		[]omniUploadFile{{field: "attachments", name: "../../etc/passwd", mime: "text/plain", data: []byte("x")}}), 200)
	nested := omniLastChatItem(t, a, credential, sessionOne, "omni")
	require.Equal(t, "passwd", nested["attachments"].([]any)[0].(map[string]any)["name"])
}

// The MCP initialize response announces the optional additions, so a client can
// detect them without probing.
func TestOmniMCPAttachmentCapability(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	response := omniJSON(t, a.request("POST", "/api/omni/mcp", credential,
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"}), 200)
	omni := response["result"].(map[string]any)["capabilities"].(map[string]any)["omni"].(map[string]any)
	require.Equal(t, float64(6), omni["core"])
	require.Equal(t, true, omni["attachments"])
	require.Equal(t, true, omni["agent_last_prompt"])
}

// Only a whitelisted stored mime is served inline; anything else (html, svg,
// unknown bytes) is a download of opaque octets, with a quoted file name set by
// us and the sandbox headers on every answer.
func TestOmniChatAttachmentDisposition(t *testing.T) {
	a := newOmniTestAPI(t)
	for _, tc := range []struct {
		name, mime, wantType, wantDisposition string
	}{
		{"erro.png", "image/png", "image/png", "inline"},
		{"nota.m4a", "audio/mp4", "audio/mp4", "inline"},
		{"clipe.mp4", "video/mp4", "video/mp4", "inline"},
		{"contrato.pdf", "application/pdf", "application/pdf", "inline"},
		{"diagrama.svg", "image/svg+xml", "application/octet-stream", "attachment"},
		{"pagina.html", "text/html", "application/octet-stream", "attachment"},
		{"script.js", "text/javascript", "application/octet-stream", "attachment"},
		{"dados.bin", "application/octet-stream", "application/octet-stream", "attachment"},
	} {
		posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni", "body": tc.name},
			[]omniUploadFile{{field: "attachments", name: tc.name, mime: tc.mime, data: []byte("bytes")}}), 200)
		res := a.request("GET", "/api/omni/chat/"+posted["message_id"].(string)+"/attachments/"+tc.name, a.token, nil)
		require.Equal(t, 200, res.Code, res.Body.String())
		require.Equal(t, tc.wantType, res.Header().Get("Content-Type"), tc.name)
		disposition, params, err := mime.ParseMediaType(res.Header().Get("Content-Disposition"))
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.wantDisposition, disposition, tc.name)
		require.Equal(t, tc.name, params["filename"], tc.name)
		require.Equal(t, "nosniff", res.Header().Get("X-Content-Type-Options"), tc.name)
		require.Equal(t, "sandbox; default-src 'none'", res.Header().Get("Content-Security-Policy"), tc.name)
	}

	// A non-ASCII name is quoted in ASCII and repeated RFC 5987 encoded.
	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni", "body": "acentos"},
		[]omniUploadFile{{field: "attachments", name: "relatório final.pdf", mime: "application/pdf", data: []byte("%PDF")}}), 200)
	res := a.request("GET", "/api/omni/chat/"+posted["message_id"].(string)+"/attachments/"+url.PathEscape("relatório final.pdf"), a.token, nil)
	require.Equal(t, 200, res.Code, res.Body.String())
	disposition := res.Header().Get("Content-Disposition")
	require.Equal(t, `inline; filename="relat_rio final.pdf"; filename*=UTF-8''relat%C3%B3rio%20final.pdf`, disposition)
	kind, params, err := mime.ParseMediaType(disposition)
	require.NoError(t, err)
	require.Equal(t, "inline", kind)
	// The quoted name is the sanitized one; filename* carries the original.
	require.Equal(t, "relatório final.pdf", params["filename"])
}

// The file field is protected: the generic PB /api/files route never serves a
// chat file without a file token, only the authenticated chat route does.
func TestOmniChatAttachmentFilesRouteProtected(t *testing.T) {
	a := newOmniTestAPI(t)
	_, enzoToken, _ := omniChatPartner(t, a, "enzo-protected@example.com", "enzo", "Enzo laptop")
	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token,
		map[string]string{"channel": "enzo", "body": "sigiloso"},
		[]omniUploadFile{{field: "attachments", name: "segredo.pdf", mime: "application/pdf", data: []byte("%PDF-secret")}}), 200)
	id := posted["message_id"].(string)
	message, err := a.app.FindRecordById("mm_chat_messages", id)
	require.NoError(t, err)
	stored := message.GetStringSlice("attachments")
	require.Len(t, stored, 1)

	filesPath := "/api/files/mm_chat_messages/" + id + "/" + stored[0]
	// No token, and even a valid PB auth token of a DM side: /api/files wants a
	// file token for a protected field and never gets one here.
	for _, token := range []string{"", a.token, enzoToken} {
		res := a.request("GET", filesPath, token, nil)
		require.NotEqual(t, 200, res.Code, res.Body.String())
		require.NotContains(t, res.Body.String(), "%PDF-secret")
	}
	// The chat route still serves it to both sides of the DM.
	for _, token := range []string{a.token, enzoToken} {
		res := a.request("GET", "/api/omni/chat/"+id+"/attachments/segredo.pdf", token, nil)
		require.Equal(t, 200, res.Code, res.Body.String())
		require.Equal(t, "%PDF-secret", res.Body.String())
	}
}

// Two files uploaded with the same original name stay addressable: the second
// is stored as "name (2).ext".
func TestOmniChatAttachmentDuplicateNames(t *testing.T) {
	a := newOmniTestAPI(t)
	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token, map[string]string{"channel": "omni"},
		[]omniUploadFile{
			{field: "attachments", name: "foto.png", mime: "image/png", data: []byte("primeira")},
			{field: "attachments", name: "foto.png", mime: "image/png", data: []byte("segunda")},
			{field: "attachments", name: "foto.png", mime: "image/png", data: []byte("terceira")},
			{field: "attachments", name: "notas", mime: "text/plain", data: []byte("sem extensao")},
			{field: "attachments", name: "notas", mime: "text/plain", data: []byte("outra")},
		}), 200)
	id := posted["message_id"].(string)
	message, err := a.app.FindRecordById("mm_chat_messages", id)
	require.NoError(t, err)
	// The placeholder body of a multi-file post counts the files.
	require.Equal(t, "\U0001F4CE 5 arquivos", message.GetString("body"))

	for name, want := range map[string]string{
		"foto.png":     "primeira",
		"foto (2).png": "segunda",
		"foto (3).png": "terceira",
		"notas":        "sem extensao",
		"notas (2)":    "outra",
	} {
		res := a.request("GET", "/api/omni/chat/"+id+"/attachments/"+url.PathEscape(name), a.token, nil)
		require.Equal(t, 200, res.Code, name)
		require.Equal(t, want, res.Body.String(), name)
	}
}

// The expiry sweep removes every expired message that carries files, not only
// the first page, and the bulk delete of the text messages never drops a row
// whose files are still stored.
func TestOmniChatAttachmentExpiryAllBatches(t *testing.T) {
	a := newOmniTestAPI(t)
	t.Cleanup(megamind.OmniSetChatExpireBatchForTest(2)) // 5 file messages = 3 pages
	type storedFile struct{ path string }
	files := []storedFile{}
	ids := []string{}
	for i := range 5 {
		posted := omniJSON(t, a.multipart(t, "/api/omni/chat", a.token,
			map[string]string{"channel": "omni", "body": fmt.Sprintf("anexo %d", i)},
			[]omniUploadFile{{field: "attachments", name: fmt.Sprintf("f%d.bin", i), data: []byte("x")}}), 200)
		ids = append(ids, posted["message_id"].(string))
	}
	textPost := omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{"channel": "omni", "body": "texto"}), 200)
	ids = append(ids, textPost["message_id"].(string))

	for _, id := range ids {
		message, err := a.app.FindRecordById("mm_chat_messages", id)
		require.NoError(t, err)
		for _, name := range message.GetStringSlice("attachments") {
			files = append(files, storedFile{message.BaseFilesPath() + "/" + name})
		}
		message.Set("expires_at", time.Now().Add(-time.Hour))
		require.NoError(t, a.app.Save(message))
	}
	require.Len(t, files, 5)
	megamind.OmniExpireForTest(a.app)

	for _, id := range ids {
		_, err := a.app.FindRecordById("mm_chat_messages", id)
		require.Error(t, err, id)
	}
	// PB deletes the storage prefix of a deleted record in the background.
	require.Eventually(t, func() bool {
		fsys, err := a.app.NewFilesystem()
		if err != nil {
			return false
		}
		defer fsys.Close()
		for _, file := range files {
			exists, err := fsys.Exists(file.path)
			if err != nil || exists {
				return false
			}
		}
		return true
	}, 5*time.Second, 20*time.Millisecond)
}

// Guard against a copy/paste of the JSON branch into the multipart one: an
// unauthenticated multipart post is still unauthenticated.
func TestOmniChatAttachmentPostUnauthenticated(t *testing.T) {
	a := newOmniTestAPI(t)
	res := a.multipart(t, "/api/omni/chat", "", map[string]string{"channel": "omni", "body": "oi"},
		[]omniUploadFile{{field: "attachments", name: "a.txt", mime: "text/plain", data: []byte("x")}})
	require.Equal(t, http.StatusUnauthorized, res.Code)
	require.True(t, strings.Contains(res.Body.String(), "unauthenticated"), res.Body.String())
}

func TestOmniChatAgentAttachmentPost(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	a.tool(t, credential, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	file := []omniUploadFile{{field: "attachments", name: "relatorio.pdf", mime: "application/pdf", data: []byte("%PDF-fake")}}

	posted := omniJSON(t, a.multipart(t, "/api/omni/chat", credential,
		map[string]string{"session_id": sessionOne, "channel": "omni", "body": "o relatório", "request_id": "8f14e45f-ceea-467a-9a3c-1e9b1c2d3e4f"}, file), 200)
	require.NotEmpty(t, posted["message_id"])
	item := omniLastChatItem(t, a, credential, sessionOne, "omni")
	require.Equal(t, "agent", item["author_kind"])
	require.Equal(t, sessionOne, item["author_session"])
	require.Len(t, item["attachments"].([]any), 1)

	again := omniJSON(t, a.multipart(t, "/api/omni/chat", credential,
		map[string]string{"session_id": sessionOne, "channel": "omni", "body": "o relatório", "request_id": "8f14e45f-ceea-467a-9a3c-1e9b1c2d3e4f"}, file), 200)
	require.Equal(t, posted["message_id"], again["message_id"])

	omniJSON(t, a.multipart(t, "/api/omni/chat", credential, map[string]string{"channel": "omni", "body": "x"}, file), 404)
	omniJSON(t, a.multipart(t, "/api/omni/chat", credential,
		map[string]string{"session_id": "00000000-0000-4000-8000-000000000099", "channel": "omni"}, file), 404)
	omniJSON(t, a.request("POST", "/api/omni/chat", credential, map[string]any{"channel": "omni", "body": "x"}), 401)
}

func TestOmniChatAgentAttachmentForeignSession(t *testing.T) {
	a := newOmniTestAPI(t)
	owner, _ := a.enroll(t)
	other, _ := a.enroll(t)
	a.tool(t, owner, "register_agent", map[string]any{
		"session_id": sessionOne, "project_id": "mainframe", "harness": "pi", "label": "Gateway rewrite work"})
	res := a.multipart(t, "/api/omni/chat", other, map[string]string{"session_id": sessionOne, "channel": "omni", "body": "x"},
		[]omniUploadFile{{field: "attachments", name: "a.txt", mime: "text/plain", data: []byte("x")}})
	require.Equal(t, http.StatusForbidden, res.Code, res.Body.String())
}

// A denied upload must not read from the request body at all.
type omniUnreadUpload struct{ reads int }

func (b *omniUnreadUpload) Read([]byte) (int, error) {
	b.reads++
	return 0, fmt.Errorf("upload body was read")
}

func assertOmniUploadRejectedBeforeRead(t *testing.T, a *omniTestAPI, token string, status int) {
	t.Helper()
	body := &omniUnreadUpload{}
	req := httptest.NewRequest("POST", "https://mainframe.example/api/omni/chat", body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	rec := httptest.NewRecorder()
	a.mux.ServeHTTP(rec, req)
	omniJSON(t, rec, status)
	require.Zero(t, body.reads)
}

func TestOmniChatReadonlyDeviceUpload(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	a.user.Set("role", "readonly")
	require.NoError(t, a.app.Save(a.user))
	assertOmniUploadRejectedBeforeRead(t, a, credential, http.StatusForbidden)
}

func TestOmniChatUploadChecksSharedQuotaBeforeReading(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	for i := 0; i < 30; i++ {
		omniJSON(t, a.request("POST", "/api/omni/chat", a.token, map[string]any{
			"channel": "omni", "body": fmt.Sprintf("chat post %d", i),
		}), http.StatusOK)
	}
	for _, token := range []string{a.token, credential} {
		assertOmniUploadRejectedBeforeRead(t, a, token, http.StatusTooManyRequests)
	}
}

func TestOmniChatUploadAttemptsCountBeforeParsing(t *testing.T) {
	a := newOmniTestAPI(t)
	credential, _ := a.enroll(t)
	for i := 0; i < 30; i++ {
		req := httptest.NewRequest("POST", "https://mainframe.example/api/omni/chat", strings.NewReader("not multipart"))
		req.Header.Set("Authorization", "Bearer "+a.token)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
		rec := httptest.NewRecorder()
		a.mux.ServeHTTP(rec, req)
		omniJSON(t, rec, http.StatusBadRequest)
	}
	assertOmniUploadRejectedBeforeRead(t, a, credential, http.StatusTooManyRequests)
}

func TestOmniChatBinaryAttachmentCompatibilityAndInspection(t *testing.T) {
	a := newOmniTestAPI(t)
	sender, _ := a.enroll(t)
	_, _, bob := omniChatPartner(t, a, "binary-receiver@example.com", "binary-receiver", "Receiver laptop")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent"})
	var encoded bytes.Buffer
	require.NoError(t, png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	img := encoded.Bytes()
	opaque := append(bytes.Clone(img), 0, 1, 2)
	upload := func(path string, args map[string]any, data []byte, status int) {
		raw, err := json.Marshal(args)
		require.NoError(t, err)
		fields := map[string]string{"args": string(raw)}
		token := sender
		if path == "/api/omni/chat" {
			token = a.token
			fields = map[string]string{"channel": "omni", "body": "Fixture image"}
		}
		resp := a.multipart(t, path, token, fields, []omniUploadFile{{"attachments", "fixture.png", "image/png", data}})
		omniJSON(t, resp, status)
	}
	upload("/api/omni/chat", nil, img, 200)
	upload("/api/omni/send", map[string]any{"session_id": sessionOne, "to": sessionTwo, "request_id": requestIDOne, "body": "Fixture"}, opaque, 200)
	t.Setenv("MEGAMIND_INBOX_ELIGIBLE_ONLY_OMNI", "1")
	omniHello(t, a, sender, map[string]any{"session_id": sessionOne, "label": "Sender agent", "agent_protocol": "v7"})
	omniHello(t, a, bob, map[string]any{"session_id": sessionTwo, "label": "Receiving agent", "agent_protocol": "v7"})
	args := map[string]any{"session_id": sessionOne, "to": sessionTwo, "request_id": requestIDTwo, "body": "Fixture"}
	upload("/api/omni/send", map[string]any{"v7": args}, opaque, 400)
	upload("/api/omni/send", map[string]any{"v7": args}, img, 200)
}
