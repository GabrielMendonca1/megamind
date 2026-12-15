package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// Synthetic data only: example.com addresses and fixed fake hub ids.
const legacyEmail = "legacy-person@example.com"
const legacyUser = "legacyuser0001"
const legacyPrint = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type legacyCallLog struct {
	path string
	body map[string]any
}

// legacyHub is a mock hub. It verifies the site's directory signature and
// answers the two review routes as configured; ordinary PUTs return 200.
type legacyHub struct {
	mu        sync.Mutex
	key       ed25519.PublicKey
	calls     []legacyCallLog
	candidate func(map[string]any) (int, any)
	link      func(map[string]any) (int, any)
	puts      int
}

func (h *legacyHub) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "MegamindDirectory ts=")
	ts, sig, split := strings.Cut(raw, ",sig=")
	signature, e := base64.StdEncoding.DecodeString(sig)
	digest := sha256.Sum256(body)
	msg := fmt.Sprintf("megamind-directory-v1\nomni\n%s\n%s\n%s\n%x", r.Method, r.URL.Path, ts, digest)
	h.mu.Lock()
	defer h.mu.Unlock()
	if !ok || !split || e != nil || !ed25519.Verify(h.key, []byte(msg), signature) {
		respond(w, 401, map[string]string{"error": "bad_signature"})
		return
	}
	var in map[string]any
	_ = json.Unmarshal(body, &in)
	h.calls = append(h.calls, legacyCallLog{r.URL.Path, in})
	reply := func(fn func(map[string]any) (int, any)) {
		status, v := fn(in)
		if s, isText := v.(string); isText {
			w.WriteHeader(status)
			io.WriteString(w, s)
			return
		}
		respond(w, status, v)
	}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/link-candidate"):
		reply(h.candidate)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/link"):
		reply(h.link)
	case r.Method == http.MethodPut:
		h.puts++
		respond(w, 200, map[string]bool{"ok": true})
	case r.Method == http.MethodGet:
		respond(w, 200, []any{})
	default:
		w.WriteHeader(404)
	}
}

func (h *legacyHub) routeCalls(suffix string) []legacyCallLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []legacyCallLog
	for _, c := range h.calls {
		if strings.HasSuffix(c.path, suffix) {
			out = append(out, c)
		}
	}
	return out
}

type legacyEnv struct {
	f               *fixture
	hub             *legacyHub
	founder, target *browserTest
	founderID       string
	targetID        string
}

func goodCandidate(map[string]any) (int, any) {
	return 200, map[string]any{"candidate": map[string]string{"user": legacyUser, "email": legacyEmail, "name": "Pessoa Sintética", "legacy_role": "admin", "created": "2025-01-01 00:00:00.000Z"}, "fingerprint": legacyPrint}
}

func newLegacyEnv(t *testing.T) *legacyEnv {
	t.Setenv("CONTROL_LEGACY_LINK_REVIEW", "1")
	h := &legacyHub{candidate: goodCandidate}
	server := httptest.NewTLSServer(http.HandlerFunc(h.serve))
	t.Cleanup(server.Close)
	f := newFixture(t, publicHubClient(server))
	h.key = f.s.syncKey.Public().(ed25519.PublicKey)
	env := &legacyEnv{f: f, hub: h, founder: f.signIn(t, founderEmail), target: f.signIn(t, legacyEmail)}
	id := func(b *browserTest) string {
		return f.s.browser(&http.Request{Header: http.Header{"Cookie": {b.session.String()}}}).ID
	}
	env.founderID, env.targetID = id(env.founder), id(env.target)
	h.link = func(in map[string]any) (int, any) {
		return 200, map[string]any{"linked": true, "review": in["review"], "account": env.targetID, "user": in["user"], "rev": 1}
	}
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT INTO companies(slug,name,state,origin,api_prefix,registration_secret,verify_at) VALUES('omni','Omni Sintética','active',?,?,'',?)`, hubOrigin, hubPrefix, f.s.unix()+100000)
		exec(tx, `INSERT INTO memberships VALUES('omni',?,'owner',?,1,'active')`, env.founderID, f.s.unix())
		exec(tx, `INSERT INTO memberships VALUES('omni',?,'creator',?,1,'active')`, env.targetID, f.s.unix())
		f.s.queueMember(tx, "omni", env.targetID)
		exec(tx, `UPDATE deliveries SET link_required=1,due=NULL WHERE account=?`, env.targetID)
	})
	return env
}

func (e *legacyEnv) review(t *testing.T, b *browserTest) string {
	t.Helper()
	w := e.f.page(b, "/companies/omni/legacy-links/"+e.targetID+"/review", url.Values{})
	status(t, w, 303)
	return w.Header().Get("Location")
}

func (e *legacyEnv) confirm(b *browserTest, location, pair string) *httptest.ResponseRecorder {
	return e.f.page(b, location+"/confirm", url.Values{"confirm": {"yes"}, "pair": {pair}})
}

func (e *legacyEnv) delivery(t *testing.T) (linkRequired bool, due sql.NullInt64) {
	t.Helper()
	if !scan(e.f.s.db.QueryRow(`SELECT link_required,due FROM deliveries WHERE company='omni' AND account=? AND kind='member'`, e.targetID), &linkRequired, &due) {
		t.Fatal("pending delivery missing")
	}
	return
}

func (e *legacyEnv) audit(t *testing.T) []string {
	var out []string
	rows(e.f.s.db, func(r *sql.Rows) { var a, o string; scan(r, &a, &o); out = append(out, a+":"+o) }, `SELECT action,outcome FROM legacy_link_audit ORDER BY id`)
	return out
}

func TestLegacyReviewOffByDefault(t *testing.T) {
	env := newLegacyEnv(t)
	t.Setenv("CONTROL_LEGACY_LINK_REVIEW", "")
	status(t, env.f.page(env.founder, "/companies/omni/legacy-links", nil), 404)
	status(t, env.f.page(env.founder, "/companies/omni/legacy-links/"+env.targetID+"/review", url.Values{}), 404)
	if env.f.s.legacyReviewAvailable("omni", env.founderID) {
		t.Fatal("available while disabled")
	}
	if len(env.hub.routeCalls("")) != 0 {
		t.Fatal("hub contacted while disabled")
	}
}

func TestLegacyReviewHappyPath(t *testing.T) {
	env := newLegacyEnv(t)
	f := env.f
	if !f.s.legacyReviewAvailable("omni", env.founderID) || f.s.legacyReviewAvailable("omni", env.targetID) {
		t.Fatal("availability must follow founder + owner")
	}
	w := f.page(env.founder, "/companies/omni/legacy-links", nil)
	status(t, w, 200)
	pageContains(t, w, legacyEmail, "Revisar vínculo")
	location := env.review(t, env.founder)
	calls := env.hub.routeCalls("/link-candidate")
	if len(calls) != 1 || calls[0].path != hubPrefix+"/directory/members/"+env.targetID+"/link-candidate" {
		t.Fatalf("candidate calls = %+v", calls)
	}
	in := calls[0].body
	var pending string
	scan(f.s.db.QueryRow(`SELECT body FROM deliveries WHERE account=?`, env.targetID), &pending)
	if in["tenant"] != "omni" || in["reviewer"] != env.founderID || in["reviewer_rev"] != float64(1) || in["member"] != pending || len(in) != 4 {
		t.Fatalf("candidate body = %+v", in)
	}
	w = f.page(env.founder, location, nil)
	status(t, w, 200)
	pageContains(t, w, legacyEmail, legacyUser, "função anterior: admin", "acesso: membro", "Vincular este par")

	pair := env.targetID + "/" + legacyUser
	// Explicit confirmation of the exact pair is required.
	status(t, f.page(env.founder, location+"/confirm", url.Values{"pair": {pair}}), 400)
	status(t, env.confirm(env.founder, location, env.targetID+"/otheruser"), 400)
	// The target cannot see or confirm the founder's review.
	status(t, f.page(env.target, location, nil), 403)
	// A cross-site form post is refused before any state change.
	r := httptest.NewRequest("POST", issuer+location+"/confirm", strings.NewReader(url.Values{"confirm": {"yes"}, "pair": {pair}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://evil.example")
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	r.AddCookie(env.founder.session)
	cross := httptest.NewRecorder()
	f.handler.ServeHTTP(cross, r)
	if cross.Code != 403 {
		t.Fatalf("cross-site confirm = %d", cross.Code)
	}
	if len(env.hub.routeCalls("/link")) != 0 {
		t.Fatal("link sent without explicit confirmation")
	}

	status(t, env.confirm(env.founder, location, pair), 303)
	links := env.hub.routeCalls("/link")
	if len(links) != 1 {
		t.Fatalf("link calls = %d", len(links))
	}
	lb := links[0].body
	if lb["user"] != legacyUser || lb["fingerprint"] != legacyPrint || lb["member"] != pending || lb["reviewer"] != env.founderID || !strings.HasSuffix(location, "/"+fmt.Sprint(lb["review"])) {
		t.Fatalf("link body = %+v", lb)
	}
	if lr, due := env.delivery(t); lr || !due.Valid {
		t.Fatalf("delivery not re-queued: link_required=%v due=%v", lr, due)
	}
	w = f.page(env.founder, location, nil)
	pageContains(t, w, "Vínculo confirmado", "sem novo login")
	// Confirming again is idempotent and does not call the hub twice.
	status(t, env.confirm(env.founder, location, pair), 303)
	if len(env.hub.routeCalls("/link")) != 1 {
		t.Fatal("linked review re-sent")
	}
	// The worker delivers the pending PUT right away (no new login needed).
	f.start(t)
	f.s.kick()
	eventually(t, func() bool {
		return count(f.s.readDB, `SELECT count(*) FROM deliveries WHERE account=?`, env.targetID) == 0
	})
	if got := strings.Join(env.audit(t), ","); got != "inspect:candidate,confirm:sent,link:linked" {
		t.Fatalf("audit = %s", got)
	}
	var auditText string
	rows(f.s.db, func(r *sql.Rows) { var s string; scan(r, &s); auditText += s }, `SELECT company||account||reviewer||review||user||action||outcome FROM legacy_link_audit`)
	if strings.Contains(auditText, "@") {
		t.Fatal("audit must not store email addresses")
	}
}

func TestLegacyReviewAuthorization(t *testing.T) {
	env := newLegacyEnv(t)
	f := env.f
	// An owner who is not a founder cannot review.
	other := f.signIn(t, "owner2@example.com")
	otherID := f.s.browser(&http.Request{Header: http.Header{"Cookie": {other.session.String()}}}).ID
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `INSERT INTO memberships VALUES('omni',?,'owner',?,1,'active')`, otherID, f.s.unix())
	})
	w := f.page(other, "/companies/omni/legacy-links", nil)
	status(t, w, 403)
	pageContains(t, w, "fundador autorizado")
	// A founder who is only a creator cannot review.
	f.s.founders["owner2@example.com"] = true
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE memberships SET role='creator' WHERE account=?`, otherID) })
	status(t, f.page(other, "/companies/omni/legacy-links", nil), 403)
	// A founder owner whose own membership is not synced cannot review.
	f.s.write(func(tx *sql.Tx) {
		exec(tx, `UPDATE memberships SET role='owner',rev=2 WHERE account=?`, otherID)
		f.s.queueMember(tx, "omni", otherID)
	})
	w = f.page(other, "/companies/omni/legacy-links", nil)
	status(t, w, 409)
	pageContains(t, w, "reviewer_not_synced")
	// Nobody reviews their own link, even a founder.
	f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE deliveries SET link_required=1,due=NULL WHERE account=?`, otherID) })
	status(t, f.page(other, "/companies/omni/legacy-links/"+otherID+"/review", url.Values{}), 403)
	// Another company's member is not reviewable from here.
	status(t, f.page(env.founder, "/companies/arca/legacy-links", nil), 403)
	// A member without a pending link cannot be reviewed.
	status(t, f.page(env.founder, "/companies/omni/legacy-links/acc_zzzzzzzzzzzzzzzzzzzz/review", url.Values{}), 409)
	if len(env.hub.routeCalls("")) != 0 {
		t.Fatal("unauthorized requests reached the hub")
	}
	// A second founder cannot open the first founder's review.
	location := env.review(t, env.founder)
	f.s.write(func(tx *sql.Tx) { exec(tx, `DELETE FROM deliveries WHERE account=?`, otherID) })
	status(t, f.page(other, location, nil), 404)
	status(t, env.confirm(other, location, env.targetID+"/"+legacyUser), 404)
}

func TestLegacyReviewBlocksOnHubErrors(t *testing.T) {
	cases := []struct {
		name   string
		reply  func(map[string]any) (int, any)
		status int
		code   string
	}{
		{"old hub", func(map[string]any) (int, any) { return 404, "404 page not found" }, 501, "hub_outdated"},
		{"hub flag off", func(map[string]any) (int, any) {
			return 501, map[string]any{"error": map[string]any{"code": "feature_disabled"}, "flag": "MEGAMIND_DIRECTORY_LINK_REVIEW"}
		}, 501, "feature_disabled"},
		{"hub down", func(map[string]any) (int, any) { return 503, "" }, 502, "hub_unavailable"},
		{"other email", func(map[string]any) (int, any) {
			return 200, map[string]any{"candidate": map[string]string{"user": legacyUser, "email": "someone-else@example.com"}, "fingerprint": legacyPrint}
		}, 502, "hub_invalid_reply"},
		{"bad fingerprint", func(map[string]any) (int, any) {
			return 200, map[string]any{"candidate": map[string]string{"user": legacyUser, "email": legacyEmail}, "fingerprint": "x"}
		}, 502, "hub_invalid_reply"},
		{"unverified", func(map[string]any) (int, any) {
			return 409, map[string]any{"error": map[string]any{"code": "unverified_user"}}
		}, 409, "unverified_user"},
		{"reviewer not owner on hub", func(map[string]any) (int, any) {
			return 403, map[string]any{"error": map[string]any{"code": "reviewer_not_owner"}}
		}, 409, "reviewer_not_owner"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newLegacyEnv(t)
			env.hub.candidate = c.reply
			w := env.f.page(env.founder, "/companies/omni/legacy-links/"+env.targetID+"/review", url.Values{})
			status(t, w, c.status)
			pageContains(t, w, "Vínculo não realizado", c.code)
			if count(env.f.s.db, `SELECT count(*) FROM legacy_link_reviews`) != 0 {
				t.Fatal("review stored after refusal")
			}
			if lr, due := env.delivery(t); !lr || due.Valid {
				t.Fatal("refusal must leave the link pending")
			}
			if got := env.audit(t); len(got) != 1 || got[0] != "inspect:"+c.code {
				t.Fatalf("audit = %v", got)
			}
		})
	}
	t.Run("no candidate re-queues", func(t *testing.T) {
		env := newLegacyEnv(t)
		env.hub.candidate = func(map[string]any) (int, any) {
			return 404, map[string]any{"error": map[string]any{"code": "no_candidate"}}
		}
		status(t, env.f.page(env.founder, "/companies/omni/legacy-links/"+env.targetID+"/review", url.Values{}), 409)
		if _, due := env.delivery(t); !due.Valid {
			t.Fatal("no_candidate should let the ordinary sync retry")
		}
	})
}

func TestLegacyConfirmRechecksState(t *testing.T) {
	t.Run("membership changed", func(t *testing.T) {
		env := newLegacyEnv(t)
		location := env.review(t, env.founder)
		env.f.s.changeMember("omni", env.founderID, env.targetID, "owner")
		status(t, env.confirm(env.founder, location, env.targetID+"/"+legacyUser), 303)
		pageContains(t, env.f.page(env.founder, location, nil), "O estado mudou desde a revisão")
		if len(env.hub.routeCalls("/link")) != 0 {
			t.Fatal("stale review reached the hub")
		}
		if got := env.audit(t); got[len(got)-1] != "confirm:review_changed" {
			t.Fatalf("audit = %v", got)
		}
	})
	t.Run("membership removed", func(t *testing.T) {
		env := newLegacyEnv(t)
		location := env.review(t, env.founder)
		env.f.s.changeMember("omni", env.founderID, env.targetID, "")
		status(t, env.confirm(env.founder, location, env.targetID+"/"+legacyUser), 409)
		if len(env.hub.routeCalls("/link")) != 0 {
			t.Fatal("removed member was linked")
		}
	})
	t.Run("reviewer demoted", func(t *testing.T) {
		env := newLegacyEnv(t)
		location := env.review(t, env.founder)
		env.f.s.write(func(tx *sql.Tx) { exec(tx, `UPDATE memberships SET role='creator' WHERE account=?`, env.founderID) })
		status(t, env.confirm(env.founder, location, env.targetID+"/"+legacyUser), 403)
		if len(env.hub.routeCalls("/link")) != 0 {
			t.Fatal("demoted reviewer reached the hub")
		}
	})
	t.Run("expired", func(t *testing.T) {
		env := newLegacyEnv(t)
		location := env.review(t, env.founder)
		env.f.clock.Add(legacyReviewTTL + 1)
		w := env.confirm(env.founder, location, env.targetID+"/"+legacyUser)
		status(t, w, 409)
		pageContains(t, w, "review_expired")
	})
	t.Run("hub refuses", func(t *testing.T) {
		env := newLegacyEnv(t)
		env.hub.link = func(map[string]any) (int, any) {
			return 409, map[string]any{"error": map[string]any{"code": "stale_review"}}
		}
		location := env.review(t, env.founder)
		status(t, env.confirm(env.founder, location, env.targetID+"/"+legacyUser), 303)
		pageContains(t, env.f.page(env.founder, location, nil), "mudou desde a revisão")
		if lr, due := env.delivery(t); !lr || due.Valid {
			t.Fatal("refused link must stay pending")
		}
		// A failed review cannot be replayed.
		status(t, env.confirm(env.founder, location, env.targetID+"/"+legacyUser), 409)
	})
	t.Run("unknown outcome retries with the same review", func(t *testing.T) {
		env := newLegacyEnv(t)
		good := env.hub.link
		env.hub.link = func(map[string]any) (int, any) { return 503, "" }
		location := env.review(t, env.founder)
		status(t, env.confirm(env.founder, location, env.targetID+"/"+legacyUser), 303)
		pageContains(t, env.f.page(env.founder, location, nil), "repetir com segurança")
		if lr, _ := env.delivery(t); !lr {
			t.Fatal("unconfirmed link must not release the delivery")
		}
		// Mismatched success (other user) is not accepted either.
		env.hub.link = func(in map[string]any) (int, any) {
			return 200, map[string]any{"linked": true, "review": in["review"], "account": env.targetID, "user": "someoneelse01", "rev": 1}
		}
		status(t, env.confirm(env.founder, location, env.targetID+"/"+legacyUser), 303)
		if lr, _ := env.delivery(t); !lr {
			t.Fatal("mismatched reply accepted")
		}
		env.hub.link = good
		env.f.clock.Add(legacyReviewTTL + 1) // a sending review may finish after expiry
		status(t, env.confirm(env.founder, location, env.targetID+"/"+legacyUser), 303)
		links := env.hub.routeCalls("/link")
		if len(links) != 3 || links[0].body["review"] != links[2].body["review"] {
			t.Fatalf("retries must reuse the review id: %+v", links)
		}
		if lr, due := env.delivery(t); lr || !due.Valid {
			t.Fatal("link not applied after retry")
		}
	})
}
