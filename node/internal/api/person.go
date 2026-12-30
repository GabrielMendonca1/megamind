package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"megamind/node/internal/engine"
)

// personRoute is one call of a company's person API. query is the one
// parameter it takes.
type personRoute struct{ method, path, query string }

// A narrow JSON surface, not a general-purpose device-authenticated proxy.
// Dynamic segments are validated before they become part of a hub URL.
func (s *Server) personRoutes(m *http.ServeMux) {
	for _, route := range []personRoute{
		{"GET", "/people", ""}, {"GET", "/work", "task"}, {"GET", "/hive", ""}, {"POST", "/hive", ""}, {"POST", "/approvals/{id}", ""}, {"GET", "/conversations", ""}, {"GET", "/conversations/{with}/messages", "since"}, {"POST", "/messages", ""}, {"POST", "/requests", ""},
		{"GET", "/spaces", "project"}, {"GET", "/spaces/{id}", ""}, {"POST", "/spaces", ""}, {"POST", "/spaces/{id}/join", ""}, {"POST", "/spaces/{id}/leave", ""}, {"PATCH", "/spaces/{id}", ""}, {"DELETE", "/spaces/{id}", ""}} {
		handle := limited(30*time.Second, func(w http.ResponseWriter, r *http.Request) {
			out, err := s.personRequest(w, r, route)
			answer(w, out, err)
		})
		if route.method != "GET" {
			handle = companyWrite(handle)
		}
		m.HandleFunc(route.method+" /v1/companies/{slug}"+route.path, handle)
	}
}

func (s *Server) personRequest(w http.ResponseWriter, r *http.Request, route personRoute) (any, error) {
	path := route.path
	for _, key := range []string{"id", "with"} {
		if !strings.Contains(path, "{"+key+"}") {
			continue
		}
		v := r.PathValue(key)
		if v == "" || len(v) > 128 || strings.ContainsAny(v, "/\\%") || v == "." || v == ".." {
			return nil, badRequest(nil)
		}
		path = strings.Replace(path, "{"+key+"}", url.PathEscape(v), 1)
	}
	if route.query != "" {
		if value := r.URL.Query().Get(route.query); value != "" {
			path += "?" + url.Values{route.query: {value}}.Encode()
		}
	}
	lease, err := s.E.PersonLease(r.Context(), account(r), r.PathValue("slug"))
	switch {
	case errors.Is(err, engine.ErrHubProxyAccountChanged):
		return nil, refused{409, "account_changed", err}
	case errors.Is(err, engine.ErrVaultUnavailable):
		return nil, refused{503, "vault_unavailable", err}
	case err != nil:
		return nil, refused{404, "not_enrolled", nil}
	}
	defer lease.Close()
	var body io.Reader
	if route.method == "POST" || route.method == "PATCH" {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			return nil, refused{413, "request_too_large", nil}
		}
		if len(raw) > 0 && !json.Valid(raw) {
			return nil, badRequest(nil)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(r.Context(), route.method, lease.Company.API()+"/person"+path, body)
	if err != nil {
		return nil, badRequest(nil)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := lease.Do(req)
	if err != nil {
		return nil, refused{502, "hub_unavailable", nil}
	}
	defer resp.Body.Close()
	// PocketBase versions may return HTML (SPA fallback) or a generic 404
	// for an unregistered route. A real not_found from this API is marked.
	if resp.Header.Get("Megamind-Person-API") != "1" && (resp.StatusCode == 404 || resp.StatusCode == 405 || resp.StatusCode == 200) {
		return nil, refused{501, "unsupported_feature", errors.New("update the company hub for person chat and shared spaces")}
	}
	const maxReply = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil || len(raw) > maxReply || lease.ContainsBearer(raw) || lease.Context().Err() != nil {
		return nil, refused{502, "invalid_hub_response", nil}
	}
	if resp.StatusCode >= 400 {
		var problem struct {
			Error struct{ Code, Message string }
		}
		if json.Unmarshal(raw, &problem) != nil || problem.Error.Code == "" {
			return nil, refused{resp.StatusCode, "hub_error", nil}
		}
		return nil, refused{resp.StatusCode, problem.Error.Code, errors.New(problem.Error.Message)}
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if (resp.StatusCode != 200 && resp.StatusCode != 201) || !json.Valid(raw) {
		return nil, refused{502, "invalid_hub_response", nil}
	}
	if features := resp.Header.Get("Megamind-Person-Features"); features != "" {
		w.Header().Set("Megamind-Person-Features", features)
	}
	return withStatus{resp.StatusCode, json.RawMessage(raw)}, nil
}
