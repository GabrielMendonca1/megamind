package megamind

// Reviewed legacy link (directory contract §4.3.1). The site asks, with the
// signed directory protocol, for the one legacy user that blocks a pending
// membership with 409 link_required, and later asks the hub to link that exact
// (account, user) pair after a founder who is a synced owner confirms it.
//
// The hub never links by email alone: the email conflict only nominates the
// candidate, and the link needs the signed review, an active owner reviewer
// at the exact revision the site saw, a verified local user that no member
// row and no legacy removal claims, and the unchanged candidate fingerprint.
// Everything is rechecked inside the write transaction. The feature is off
// unless MEGAMIND_DIRECTORY_LINK_REVIEW=1; the beszel megamind link CLI is
// unaffected.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"
)

const (
	directoryLinkReviewFeature = "directory_link_review"
	directoryLinkReviewFlag    = "MEGAMIND_DIRECTORY_LINK_REVIEW"
)

var directoryLinkReviewID = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
var directoryLinkFingerprint = regexp.MustCompile(`^[0-9a-f]{64}$`)

func directoryLinkReviewEnabled() bool { return os.Getenv(directoryLinkReviewFlag) == "1" }

func directoryRegisterLinkReview(g *router.RouterGroup[*core.RequestEvent]) {
	handle := func(confirm bool) func(*core.RequestEvent) error {
		return func(e *core.RequestEvent) error {
			account := e.Request.PathValue("account")
			return directorySync(e, nil, func(tx core.App, raw []byte) (directoryReply, error) {
				return directoryLinkReviewApply(tx, account, raw, confirm)
			}, nil)
		}
	}
	links := g.Group("/directory/members/{account}").Unbind(apis.DefaultActivityLoggerMiddlewareId)
	links.POST("/link-candidate", handle(false))
	links.POST("/link", handle(true))
}

type directoryLinkRequest struct {
	Tenant      string `json:"tenant"`
	Review      string `json:"review"`
	Reviewer    string `json:"reviewer"`
	ReviewerRev int64  `json:"reviewer_rev"`
	// Member is the exact body of the pending site PUT, so the link stores
	// the same body hash and the queued PUT then returns 200 unchanged.
	Member      string `json:"member"`
	User        string `json:"user,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

type directoryLinkCandidate struct {
	User       string `json:"user"`
	Email      string `json:"email"`
	Name       string `json:"name"`
	LegacyRole string `json:"legacy_role"`
	Created    string `json:"created"`
}

func directoryLinkFail(status int, code, message string) directoryReply {
	return directoryError(status, code, message)
}

// directoryLinkReviewApply runs inside the signed directory transaction.
func directoryLinkReviewApply(tx core.App, account string, raw []byte, confirm bool) (directoryReply, error) {
	if !directoryLinkReviewEnabled() {
		return directoryDisabledReply(directoryLinkReviewFeature, directoryLinkReviewFlag), nil
	}
	if !directoryAccountLogin() && !directoryEnforced(tx) {
		return directoryDisabledReply("account_login", "MEGAMIND_ACCOUNT_LOGIN"), nil
	}
	var in directoryLinkRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	invalid := directoryLinkFail(400, "invalid_request", "Invalid link review.")
	if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || !directoryAccount.MatchString(account) ||
		!directoryAccount.MatchString(in.Reviewer) || in.ReviewerRev < 1 || len(in.Member) > 4096 {
		return invalid, nil
	}
	if in.Tenant != Tenant() {
		return directoryLinkFail(409, "tenant_mismatch", "This review belongs to another company."), nil
	}
	if confirm && (!directoryLinkReviewID.MatchString(in.Review) || in.User == "" || len(in.User) > 15 || !directoryLinkFingerprint.MatchString(in.Fingerprint)) {
		return invalid, nil
	}
	if !confirm && (in.Review != "" || in.User != "" || in.Fingerprint != "") {
		return invalid, nil
	}
	member, ok := directoryLinkMember(in.Member)
	if !ok {
		return invalid, nil
	}
	if confirm {
		// Idempotency: a retried confirmation returns the first result; a
		// different pair under the same review id is refused.
		var prior struct {
			Account     string `db:"account"`
			User        string `db:"user"`
			Fingerprint string `db:"fingerprint"`
			Rev         int64  `db:"rev"`
		}
		err := tx.DB().NewQuery(`SELECT account,user,fingerprint,rev FROM mm_directory_link_reviews WHERE review={:review}`).Bind(dbx.Params{"review": in.Review}).One(&prior)
		if err == nil {
			if prior.Account != account || prior.User != in.User || prior.Fingerprint != in.Fingerprint || prior.Rev != member.Rev {
				return directoryLinkFail(409, "review_conflict", "This review id was used for another pair."), nil
			}
			return directoryLinked(in.Review, account, in.User, member.Rev), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return directoryReply{}, err
		}
	}
	if account == in.Reviewer {
		return directoryLinkFail(403, "self_review", "A person cannot approve their own link."), nil
	}
	reviewer, err := directoryFind(tx, "account", in.Reviewer)
	if errors.Is(err, sql.ErrNoRows) {
		return directoryLinkFail(403, "reviewer_not_owner", "The reviewer is not a synced owner of this hub."), nil
	}
	if err != nil {
		return directoryReply{}, err
	}
	if reviewer.GetString("state") != "active" || reviewer.GetString("role") != "owner" || directoryView(reviewer).Rev != in.ReviewerRev {
		return directoryLinkFail(403, "reviewer_not_owner", "The reviewer is not a synced owner of this hub."), nil
	}
	if _, err := tx.FindRecordById("users", reviewer.GetString("user")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return directoryLinkFail(403, "reviewer_not_owner", "The reviewer is not a synced owner of this hub."), nil
		}
		return directoryReply{}, err
	}
	if _, err := directoryFind(tx, "account", account); err == nil {
		return directoryLinkFail(409, "already_linked", "This account already has a member row."), nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return directoryReply{}, err
	}
	user, err := tx.FindFirstRecordByFilter("users", "email:lower = {:email}", dbx.Params{"email": member.Email})
	if errors.Is(err, sql.ErrNoRows) {
		return directoryLinkFail(404, "no_candidate", "No legacy user blocks this membership."), nil
	}
	if err != nil {
		return directoryReply{}, err
	}
	if confirm && user.Id != in.User {
		return directoryLinkFail(409, "stale_review", "The legacy user changed since the review."), nil
	}
	if user.Id == reviewer.GetString("user") {
		return directoryLinkFail(403, "self_review", "A person cannot approve their own link."), nil
	}
	if reply, blocked, err := directoryLinkEligible(tx, user); err != nil || blocked {
		return reply, err
	}
	fingerprint := directoryLinkPrint(account, in.Reviewer, in.ReviewerRev, in.Member, user)
	if !confirm {
		return directoryJSON(200, map[string]any{
			"candidate": directoryLinkCandidate{
				User: user.Id, Email: strings.ToLower(user.Email()), Name: user.GetString("name"),
				LegacyRole: user.GetString("role"), Created: user.GetString("created"),
			},
			"fingerprint": fingerprint,
		}), nil
	}
	if fingerprint != in.Fingerprint {
		return directoryLinkFail(409, "stale_review", "The reviewed state changed; review again."), nil
	}
	members, err := tx.FindCollectionByNameOrId("mm_members")
	if err != nil {
		return directoryReply{}, err
	}
	row := core.NewRecord(members)
	row.Set("account", account)
	row.Set("user", user.Id)
	row.Set("rev", "0")
	// The site role, never the legacy role: linking cannot promote anyone.
	row.Set("role", member.Role)
	row.Set("state", "active")
	if err := tx.Save(row); err != nil {
		return directoryReply{}, err
	}
	// Apply the exact pending site body now, so access does not wait for
	// another sync round and the queued PUT becomes an idempotent 200.
	reply, removed, err := directoryApply(tx, account, []byte(in.Member), omniHash(in.Member))
	if err != nil {
		return directoryReply{}, err
	}
	if reply.Status != 200 || removed != "" {
		return directoryReply{}, errors.New("directory link: pending body was not applied")
	}
	if _, err := tx.DB().NewQuery(`INSERT INTO mm_directory_link_reviews(review,account,user,reviewer,reviewer_user,rev,fingerprint,created_at)
	 VALUES ({:review},{:account},{:user},{:reviewer},{:reviewer_user},{:rev},{:fingerprint},{:now})`).Bind(dbx.Params{
		"review": in.Review, "account": account, "user": user.Id, "reviewer": in.Reviewer, "reviewer_user": reviewer.GetString("user"),
		"rev": member.Rev, "fingerprint": fingerprint, "now": omniDate(time.Now()),
	}).Execute(); err != nil {
		return directoryReply{}, err
	}
	tx.Logger().Info("directory legacy link reviewed", "review", in.Review, "account", account, "user", user.Id, "reviewer", in.Reviewer)
	return directoryLinked(in.Review, account, user.Id, member.Rev), nil
}

func directoryLinked(review, account, user string, rev int64) directoryReply {
	return directoryJSON(http.StatusOK, map[string]any{"linked": true, "review": review, "account": account, "user": user, "rev": rev})
}

// directoryLinkMember validates the embedded site body exactly like a PUT.
func directoryLinkMember(raw string) (directoryMemberInput, bool) {
	var in directoryMemberInput
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || in.Rev < 1 || (in.Role != "owner" && in.Role != "creator") || in.State != "active" {
		return in, false
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || address.Name != "" {
		return in, false
	}
	in.Email = email
	return in, true
}

func directoryLinkEligible(tx core.App, user *core.Record) (directoryReply, bool, error) {
	if _, err := directoryFind(tx, "user", user.Id); err == nil {
		return directoryLinkFail(409, "user_linked", "This legacy user already belongs to another account."), true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return directoryReply{}, true, err
	}
	var removed int
	if err := tx.DB().NewQuery(`SELECT count(*) FROM mm_directory_removed_legacy WHERE user={:user}`).Bind(dbx.Params{"user": user.Id}).Row(&removed); err != nil {
		return directoryReply{}, true, err
	}
	if removed != 0 {
		return directoryLinkFail(409, "legacy_removed", "This legacy user was removed and cannot be linked."), true, nil
	}
	if role := user.GetString("role"); role != "admin" && role != "user" {
		return directoryLinkFail(409, "unsupported_role", "This legacy role needs an operator decision."), true, nil
	}
	if !user.Verified() {
		return directoryLinkFail(409, "unverified_user", "The legacy user has no verified email."), true, nil
	}
	return directoryReply{}, false, nil
}

// directoryLinkPrint binds a review to the reviewer, the pending revision and
// the legacy user's current state (any later edit changes "updated").
func directoryLinkPrint(account, reviewer string, reviewerRev int64, member string, user *core.Record) string {
	return omniHash(strings.Join([]string{"megamind-link-review-v1", Tenant(), account, reviewer, strconv.FormatInt(reviewerRev, 10),
		omniHash(member), user.Id, strings.ToLower(user.Email()), user.GetString("role"), strconv.FormatBool(user.Verified()),
		user.GetString("created"), user.GetString("updated")}, "\n"))
}
