package megamind

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"

	"github.com/pocketbase/pocketbase/core"
)

// The Space tools (list_spaces, read_space) run the person route handlers,
// so every rule (membership, visibility) stays in one place. An OAuth client
// needs the owner grant; a device needs session control on.
func omniSpaceTool(s omniScope, name string, args map[string]any) (any, *omniFailure) {
	if f := omniCan(s, omniOwnerScope, nil); f != nil {
		return nil, f
	}
	id := omniArgString(args, "space_id")
	switch name {
	case "spaces":
		q := url.Values{}
		if p := omniArgString(args, "project_id"); p != "" {
			q.Set("project", p)
		}
		return omniPersonCall(s, http.MethodGet, "/spaces", map[string]string{"id": id}, q, nil, spaceList)
	case "space_read":
		q := url.Values{}
		if since := omniArgString(args, "since"); since != "" {
			q.Set("since", since)
		}
		return omniPersonCall(s, http.MethodGet, "/conversations/space:"+id+"/messages", map[string]string{"with": "space:" + id}, q, nil, personMessages)
	}
	return nil, omniFail("unknown_tool")
}

// omniPersonCall runs a person route handler for the MCP caller and returns
// its JSON body, or its error as a failure.
func omniPersonCall(s omniScope, method, path string, values map[string]string, q url.Values, body any, fn func(*core.RequestEvent, omniScope) error) (any, *omniFailure) {
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, omniFail("invalid_request")
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	target := companyAPIPrefix() + "/person" + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range values {
		if v != "" {
			req.SetPathValue(k, v)
		}
	}
	rec := httptest.NewRecorder()
	e := &core.RequestEvent{App: s.app}
	e.Request, e.Response = req, rec
	if s.user != nil && method != http.MethodGet && s.user.GetString("role") == "readonly" {
		return nil, omniFail("forbidden")
	}
	if err := fn(e, s); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	var out map[string]any
	if json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		return nil, omniFail("upstream_failure")
	}
	if rec.Code >= 300 {
		code := "upstream_failure"
		if failure, ok := out["error"].(map[string]any); ok {
			if c, ok := failure["code"].(string); ok && omniStatuses[c] != 0 {
				if message, _ := failure["message"].(string); message != "" {
					return nil, &omniFailure{Code: c, Message: message}
				}
				code = c
			}
		}
		return nil, omniFail(code)
	}
	return out, nil
}
