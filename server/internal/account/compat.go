package account

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"

	"github.com/henrygd/beszel/internal/megamind"
)

// Every route kept only for old clients. docs/one-server.md, "Old clients".
//
// mm up to 0.5.0 registers a computer in two calls, made for a site and a hub
// that were separate programs: it asks for an "assertion" about a credential,
// then trades it at the company. Both answers keep their old shape.
//
// Delete this file when no request with a Megamind-Mm-Version below the first
// release for this server, or without that header, arrived on these routes for
// 30 days after the pilots moved.

const oldAssertionAge = 120

func (s *Server) compatRoutes(m *http.ServeMux) {
	// `mm integrations` before there was a list of agents: one row, the Duet.
	m.HandleFunc("GET /api/me/personal/duet", func(w http.ResponseWriter, r *http.Request) {
		respond(w, 200, map[string]any{"connected": slices.ContainsFunc(s.agents(s.bearer(r).ID), isDuet)})
	})
	m.HandleFunc("DELETE /api/me/personal/duet", func(w http.ResponseWriter, r *http.Request) {
		s.disconnectAgent(s.bearer(r).ID, "duet")
		w.WriteHeader(204)
	})
	m.HandleFunc("POST /api/hubs/{slug}/exchange-assertion", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Hash string `json:"credential_hash"`
		}
		decode(r, &in)
		if !megamind.CredentialHash(in.Hash) {
			fail(400, "invalid_request", "credential_hash must be lowercase hex SHA-256")
		}
		slug, assertion := r.PathValue("slug"), secret(32)
		s.writeRequest(r.Context(), func(tx *sql.Tx) {
			p := s.bearerFrom(tx, r)
			if !active(tx, slug) || role(tx, slug, p.ID) == "" {
				fail(403, "not_a_member", "An active membership is required")
			}
			exec(tx, `INSERT INTO old_mm_assertions VALUES(?,?,?,?,?)`, hash(assertion), p.ID, slug, in.Hash, s.unix()+oldAssertionAge)
		})
		respond(w, 200, map[string]string{"assertion": assertion})
	})
}

// oldExchange is POST /api/<slug>/devices/exchange. An assertion works for its
// one credential until it expires, so a repeated call gets the same device.
func (s *Server) oldExchange(w http.ResponseWriter, r *http.Request, slug string) {
	var in struct {
		Assertion string `json:"assertion"`
		Hash      string `json:"credential_hash"`
		Label     string `json:"label"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil {
		fail(400, "invalid_request", "Invalid JSON body")
	}
	c := s.company(slug)
	var device megamind.Device
	s.writeRequest(r.Context(), func(tx *sql.Tx) {
		var account string
		// Signing out everywhere deletes the assertion; a removal is seen by the company.
		if !scan(tx.QueryRow(`SELECT account FROM old_mm_assertions WHERE hash=? AND company=? AND credential_hash=? AND expires_at>?`, hash(in.Assertion), slug, in.Hash, s.unix()), &account) {
			fail(401, "invalid_assertion", "Invalid exchange assertion")
		}
		var err error
		device, err = c.AddDevice(account, in.Hash, in.Label)
		companyFailure(err)
	})
	respond(w, 200, device)
}
