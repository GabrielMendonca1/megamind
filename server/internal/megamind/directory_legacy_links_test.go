//go:build testing

package megamind_test

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// Synthetic identities only.
const (
	linkReviewer = "acc_rrrrrrrrrrrrrrrrrrrr"
	linkTarget   = "acc_tttttttttttttttttttt"
	linkOther    = "acc_oooooooooooooooooooo"
	linkReviewID = "review-0123456789abcdef"
)

type linkHub struct {
	t      *testing.T
	a      *omniTestAPI
	key    ed25519.PrivateKey
	ts     int64
	legacy *core.Record
}

func (h *linkHub) put(account string, rev int64, email, role string) int {
	body := fmt.Sprintf(`{"rev":%d,"email":%q,"name":"Synthetic","role":%q,"state":"active"}`, rev, email, role)
	h.ts++
	return directorySigned(h.a, h.key, "PUT", directoryTestPath+"/"+account, h.ts, body, body).Code
}

func linkMember(rev int64, email, role string) string {
	return fmt.Sprintf(`{"rev":%d,"email":%q,"name":"Synthetic Target","role":%q,"state":"active"}`, rev, email, role)
}

func (h *linkHub) call(route, account string, body map[string]any, status int) map[string]any {
	h.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(h.t, err)
	h.ts++
	return omniJSON(h.t, directorySigned(h.a, h.key, "POST", directoryTestPath+"/"+account+"/"+route, h.ts, string(raw), string(raw)), status)
}

func linkCode(v map[string]any) string {
	if e, ok := v["error"].(map[string]any); ok {
		return e["code"].(string)
	}
	return fmt.Sprint(v["error"])
}

func newLinkHub(t *testing.T) *linkHub {
	a, key := directoryTestHub(t)
	t.Setenv("MEGAMIND_DIRECTORY_LINK_REVIEW", "1")
	h := &linkHub{t: t, a: a, key: key, ts: time.Now().Unix()}
	require.Equal(t, 200, h.put(linkReviewer, 1, "founder@example.com", "owner"))
	legacy, err := beszelTests.CreateUserWithRole(a.app, "legacy@example.com", "password123", "admin")
	require.NoError(t, err)
	legacy.SetVerified(true)
	require.NoError(t, a.app.Save(legacy))
	h.legacy = legacy
	// The ordinary sync refuses to merge by email.
	body := linkMember(1, "legacy@example.com", "creator")
	h.ts++
	require.Equal(t, "link_required", omniJSON(t, directorySigned(a, key, "PUT", directoryTestPath+"/"+linkTarget, h.ts, body, body), 409)["error"])
	return h
}

func (h *linkHub) inspect(member string) map[string]any {
	return h.call("link-candidate", linkTarget, map[string]any{"tenant": "omni", "reviewer": linkReviewer, "reviewer_rev": 1, "member": member}, 200)
}

func (h *linkHub) confirmBody(member, user, fingerprint string) map[string]any {
	return map[string]any{"tenant": "omni", "review": linkReviewID, "reviewer": linkReviewer, "reviewer_rev": 1, "member": member, "user": user, "fingerprint": fingerprint}
}

func TestDirectoryLinkReviewIsOffByDefault(t *testing.T) {
	h := newLinkHub(t)
	t.Setenv("MEGAMIND_DIRECTORY_LINK_REVIEW", "")
	member := linkMember(1, "legacy@example.com", "creator")
	for _, route := range []string{"link-candidate", "link"} {
		v := h.call(route, linkTarget, h.confirmBody(member, h.legacy.Id, strings.Repeat("a", 64)), 501)
		require.Equal(t, "feature_disabled", linkCode(v))
		require.Equal(t, "MEGAMIND_DIRECTORY_LINK_REVIEW", v["flag"])
	}
	t.Setenv("MEGAMIND_DIRECTORY_LINK_REVIEW", "1")
	t.Setenv("MEGAMIND_ACCOUNT_LOGIN", "")
	require.Equal(t, "feature_disabled", linkCode(h.call("link-candidate", linkTarget, map[string]any{"tenant": "omni", "reviewer": linkReviewer, "reviewer_rev": 1, "member": member}, 501)))
	// Unsigned or wrongly signed requests never reach the review.
	h.ts++
	w := directorySigned(h.a, h.key, "POST", directoryTestPath+"/"+linkTarget+"/link", h.ts, `{"x":1}`, `{"x":2}`)
	require.Equal(t, 401, w.Code)
	_, err := h.a.app.FindFirstRecordByFilter("mm_members", "account = {:a}", dbx.Params{"a": linkTarget})
	require.Error(t, err)
}

func TestDirectoryLinkReviewRefusals(t *testing.T) {
	h := newLinkHub(t)
	member := linkMember(1, "legacy@example.com", "creator")
	base := func(edit func(map[string]any)) map[string]any {
		b := map[string]any{"tenant": "omni", "reviewer": linkReviewer, "reviewer_rev": 1, "member": member}
		if edit != nil {
			edit(b)
		}
		return b
	}
	cases := []struct {
		name    string
		account string
		body    map[string]any
		status  int
		code    string
	}{
		{"self review", linkReviewer, base(func(b map[string]any) { b["reviewer"] = linkReviewer }), 403, "self_review"},
		{"reviewer unknown", linkTarget, base(func(b map[string]any) { b["reviewer"] = linkOther }), 403, "reviewer_not_owner"},
		{"reviewer not synced at that rev", linkTarget, base(func(b map[string]any) { b["reviewer_rev"] = 2 }), 403, "reviewer_not_owner"},
		{"wrong tenant", linkTarget, base(func(b map[string]any) { b["tenant"] = "arca" }), 409, "tenant_mismatch"},
		{"removed body", linkTarget, base(func(b map[string]any) { b["member"] = strings.Replace(member, `"active"`, `"removed"`, 1) }), 400, "invalid_request"},
		{"no conflict", linkTarget, base(func(b map[string]any) { b["member"] = linkMember(1, "fresh@example.com", "creator") }), 404, "no_candidate"},
		{"unknown field", linkTarget, base(func(b map[string]any) { b["role"] = "owner" }), 400, "invalid_request"},
		{"inspect carries review", linkTarget, base(func(b map[string]any) { b["user"] = h.legacy.Id }), 400, "invalid_request"},
	}
	for _, c := range cases {
		require.Equal(t, c.code, linkCode(h.call("link-candidate", c.account, c.body, c.status)), c.name)
	}

	// A creator cannot review.
	require.Equal(t, 200, h.put(linkOther, 1, "creator@example.com", "creator"))
	require.Equal(t, "reviewer_not_owner", linkCode(h.call("link-candidate", linkTarget, base(func(b map[string]any) { b["reviewer"] = linkOther }), 403)))

	// The reviewer's own user is never a candidate for someone else.
	require.Equal(t, "self_review", linkCode(h.call("link-candidate", linkTarget, base(func(b map[string]any) { b["member"] = linkMember(1, "founder@example.com", "creator") }), 403)))
	// Nor is a user already linked to another account.
	require.Equal(t, "user_linked", linkCode(h.call("link-candidate", linkTarget, base(func(b map[string]any) { b["member"] = linkMember(1, "creator@example.com", "creator") }), 409)))

	// Unverified, unsupported and removed legacy users are not eligible.
	h.legacy.SetVerified(false)
	require.NoError(t, h.a.app.Save(h.legacy))
	require.Equal(t, "unverified_user", linkCode(h.call("link-candidate", linkTarget, base(nil), 409)))
	h.legacy.SetVerified(true)
	h.legacy.Set("role", "readonly")
	require.NoError(t, h.a.app.Save(h.legacy))
	require.Equal(t, "unsupported_role", linkCode(h.call("link-candidate", linkTarget, base(nil), 409)))
	h.legacy.Set("role", "admin")
	require.NoError(t, h.a.app.Save(h.legacy))
	_, err := h.a.app.DB().NewQuery(`INSERT INTO mm_directory_removed_legacy VALUES ({:u})`).Bind(dbx.Params{"u": h.legacy.Id}).Execute()
	require.NoError(t, err)
	require.Equal(t, "legacy_removed", linkCode(h.call("link-candidate", linkTarget, base(nil), 409)))
	_, err = h.a.app.FindFirstRecordByFilter("mm_members", "account = {:a}", dbx.Params{"a": linkTarget})
	require.Error(t, err, "no refusal may create a member")
}

func TestDirectoryLinkReviewConfirm(t *testing.T) {
	h := newLinkHub(t)
	member := linkMember(1, "legacy@example.com", "creator")
	v := h.inspect(member)
	candidate := v["candidate"].(map[string]any)
	require.Equal(t, h.legacy.Id, candidate["user"])
	require.Equal(t, "admin", candidate["legacy_role"])
	fingerprint := v["fingerprint"].(string)

	// Stale or mismatched reviews are refused without side effects.
	require.Equal(t, "stale_review", linkCode(h.call("link", linkTarget, h.confirmBody(member, h.legacy.Id, strings.Repeat("0", 64)), 409)))
	require.Equal(t, "stale_review", linkCode(h.call("link", linkTarget, h.confirmBody(member, "otheruser00000", fingerprint), 409)))
	require.Equal(t, "invalid_request", linkCode(h.call("link", linkTarget, h.confirmBody(member, h.legacy.Id, "short"), 400)))
	bad := h.confirmBody(member, h.legacy.Id, fingerprint)
	bad["review"] = "x"
	require.Equal(t, "invalid_request", linkCode(h.call("link", linkTarget, bad, 400)))
	// A higher site revision (role change since review) changes the fingerprint.
	require.Equal(t, "stale_review", linkCode(h.call("link", linkTarget, h.confirmBody(linkMember(2, "legacy@example.com", "owner"), h.legacy.Id, fingerprint), 409)))
	// Editing the legacy user after the review invalidates it.
	h.legacy.Set("name", "Renamed")
	require.NoError(t, h.a.app.Save(h.legacy))
	time.Sleep(5 * time.Millisecond)
	require.Equal(t, "stale_review", linkCode(h.call("link", linkTarget, h.confirmBody(member, h.legacy.Id, fingerprint), 409)))
	fingerprint = h.inspect(member)["fingerprint"].(string)

	linked := h.call("link", linkTarget, h.confirmBody(member, h.legacy.Id, fingerprint), 200)
	require.Equal(t, true, linked["linked"])
	require.Equal(t, h.legacy.Id, linked["user"])
	require.EqualValues(t, 1, linked["rev"])

	row, err := h.a.app.FindFirstRecordByFilter("mm_members", "account = {:a}", dbx.Params{"a": linkTarget})
	require.NoError(t, err)
	require.Equal(t, h.legacy.Id, row.GetString("user"))
	require.Equal(t, "1", row.GetString("rev"))
	require.Equal(t, "creator", row.GetString("role"), "a legacy admin is not promoted beyond the site role")
	require.Equal(t, "active", row.GetString("state"))
	user, err := h.a.app.FindRecordById("users", h.legacy.Id)
	require.NoError(t, err)
	require.Equal(t, "user", user.GetString("role"))

	// Idempotent retry with a new signature; conflicting reuse is refused.
	again := h.call("link", linkTarget, h.confirmBody(member, h.legacy.Id, fingerprint), 200)
	require.Equal(t, linked, again)
	require.Equal(t, "review_conflict", linkCode(h.call("link", linkTarget, h.confirmBody(member, h.legacy.Id, strings.Repeat("b", 64)), 409)))
	// A new review for the same account sees the link.
	require.Equal(t, "already_linked", linkCode(h.call("link-candidate", linkTarget, map[string]any{"tenant": "omni", "reviewer": linkReviewer, "reviewer_rev": 1, "member": member}, 409)))
	// The queued site PUT with the exact pending body is now an idempotent 200.
	h.ts++
	require.Equal(t, `{"ok":true}`, strings.TrimSpace(directorySigned(h.a, h.key, "PUT", directoryTestPath+"/"+linkTarget, h.ts, member, member).Body.String()))

	var audit struct {
		Reviewer string `db:"reviewer"`
		User     string `db:"user"`
	}
	require.NoError(t, h.a.app.DB().NewQuery(`SELECT reviewer,user FROM mm_directory_link_reviews WHERE review={:r}`).Bind(dbx.Params{"r": linkReviewID}).One(&audit))
	require.Equal(t, linkReviewer, audit.Reviewer)
	require.Equal(t, h.legacy.Id, audit.User)

	// With the member gate on, the linked legacy user works; a later removal
	// through the site still applies (tombstone semantics unchanged).
	t.Setenv("MEGAMIND_MEMBER_GATE", "1")
	token, err := user.NewAuthToken()
	require.NoError(t, err)
	require.Equal(t, 200, h.a.request("GET", "/api/omni/devices", token, nil).Code)
	removed := strings.Replace(linkMember(2, "legacy@example.com", "creator"), `"active"`, `"removed"`, 1)
	h.ts++
	require.Equal(t, 200, directorySigned(h.a, h.key, "PUT", directoryTestPath+"/"+linkTarget, h.ts, removed, removed).Code)
	require.Equal(t, 401, h.a.request("GET", "/api/omni/devices", token, nil).Code)
}

func TestDirectoryLinkReviewRevokedReviewer(t *testing.T) {
	h := newLinkHub(t)
	member := linkMember(1, "legacy@example.com", "creator")
	fingerprint := h.inspect(member)["fingerprint"].(string)
	// The reviewer is demoted between review and confirmation.
	require.Equal(t, 200, h.put(linkReviewer, 2, "founder@example.com", "creator"))
	require.Equal(t, "reviewer_not_owner", linkCode(h.call("link", linkTarget, h.confirmBody(member, h.legacy.Id, fingerprint), 403)))
	body := h.confirmBody(member, h.legacy.Id, fingerprint)
	body["reviewer_rev"] = 2
	require.Equal(t, "reviewer_not_owner", linkCode(h.call("link", linkTarget, body, 403)))
}
