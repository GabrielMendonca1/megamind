package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"megamind/node/internal/engine"
)

type personEndpoint struct{ method, path, query string }

// A narrow JSON surface, not a general-purpose device-authenticated proxy.
// Dynamic segments are validated before they become part of a hub URL.
func (s *Server) personRoutes(m *http.ServeMux) {
	for _, route := range []personEndpoint{
		{"GET", "/people", ""}, {"GET", "/conversations", ""}, {"GET", "/conversations/{with}/messages", "since"}, {"POST", "/messages", ""}, {"POST", "/requests", ""},
		{"GET", "/spaces", "project"}, {"GET", "/spaces/{id}", ""}, {"POST", "/spaces", ""}, {"POST", "/spaces/{id}/join", ""}, {"POST", "/spaces/{id}/leave", ""}, {"PATCH", "/spaces/{id}", ""}, {"DELETE", "/spaces/{id}", ""},
		{"GET", "/spaces/{id}/passes", ""}, {"POST", "/spaces/{id}/passes", ""}, {"DELETE", "/spaces/{id}/passes/{passId}", ""}} {
		handle := func(w http.ResponseWriter, r *http.Request, account string) { s.personRequest(w, r, account, route) }
		pattern := route.method + " /v1/companies/{slug}" + route.path
		if route.method == "GET" {
			m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { handle(w, r, r.Header.Get("Megamind-Account")) })
		} else {
			m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
				// Guest Space Passes can operate without a signed-in Site account.
				if s.E.IsGuestPass(r.PathValue("slug")) && len(r.Header.Values("Megamind-Account")) == 0 {
					handle(w, r, "")
					return
				}
				companyWrite(handle)(w, r)
			})
		}
	}
}

func (s *Server) personRequest(w http.ResponseWriter, r *http.Request, account string, route personEndpoint) {
	path := route.path
	for _, key := range []string{"id", "with", "passId"} {
		if !strings.Contains(path, "{"+key+"}") {
			continue
		}
		v := r.PathValue(key)
		if v == "" || len(v) > 128 || strings.ContainsAny(v, "/\\%") || v == "." || v == ".." {
			fail(w, 400, "invalid_request", nil)
			return
		}
		path = strings.Replace(path, "{"+key+"}", url.PathEscape(v), 1)
	}
	if route.query != "" {
		if value := r.URL.Query().Get(route.query); value != "" {
			path += "?" + url.Values{route.query: {value}}.Encode()
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	lease, err := s.E.PersonLease(ctx, account, r.PathValue("slug"))
	if errors.Is(err, engine.ErrHubProxyAccountChanged) {
		fail(w, 409, "account_changed", err)
		return
	}
	if errors.Is(err, engine.ErrVaultUnavailable) {
		fail(w, 503, "vault_unavailable", err)
		return
	}
	if err != nil {
		fail(w, 404, "not_enrolled", nil)
		return
	}
	defer lease.Close()
	var body io.Reader
	if route.method == "POST" || route.method == "PATCH" {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			fail(w, 413, "request_too_large", nil)
			return
		}
		if len(raw) > 0 && !json.Valid(raw) {
			fail(w, 400, "invalid_request", nil)
			return
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, route.method, lease.Company.API()+"/person"+path, body)
	if err != nil {
		fail(w, 400, "invalid_request", nil)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := lease.Do(req)
	if err != nil {
		fail(w, 502, "hub_unavailable", nil)
		return
	}
	defer resp.Body.Close()
	// PocketBase versions may return HTML (SPA fallback) or a generic 404
	// for an unregistered route. A real not_found from this API is marked.
	if resp.Header.Get("Megamind-Person-API") != "1" && (resp.StatusCode == 404 || resp.StatusCode == 405 || resp.StatusCode == 200) {
		fail(w, 501, "unsupported_feature", errors.New("update the company hub for person chat and shared spaces"))
		return
	}
	const maxReply = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
	if err != nil || len(raw) > maxReply || lease.ContainsBearer(raw) || lease.Context().Err() != nil {
		fail(w, 502, "invalid_hub_response", nil)
		return
	}
	if resp.StatusCode >= 400 {
		var problem struct {
			Error struct{ Code, Message string }
		}
		if json.Unmarshal(raw, &problem) != nil || problem.Error.Code == "" {
			fail(w, resp.StatusCode, "hub_error", nil)
			return
		}
		if resp.StatusCode == 410 && problem.Error.Code == "guest_expired" {
			s.E.PruneExpiredPass(r.PathValue("slug"))
		}
		fail(w, resp.StatusCode, problem.Error.Code, errors.New(problem.Error.Message))
		return
	}
	if (resp.StatusCode != 200 && resp.StatusCode != 201) || !json.Valid(raw) {
		fail(w, 502, "invalid_hub_response", nil)
		return
	}
	if features := resp.Header.Get("Megamind-Person-Features"); features != "" {
		w.Header().Set("Megamind-Person-Features", features)
	}
	writeJSON(w, resp.StatusCode, json.RawMessage(raw))
}
