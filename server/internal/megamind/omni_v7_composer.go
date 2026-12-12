package megamind

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

func omniHumanComposerEnabled() bool { return omniV7Env("human_composer") && omniOperatorAvailable() }

func omniV7ComposerRoute(e *core.RequestEvent) error {
	if !omniHumanComposerEnabled() {
		return omniError(e, "not_found")
	}
	// Compare the browser origin to the configured public origin, never to
	// caller-controlled Host or forwarded headers.
	public, err := url.Parse(BaseURL())
	if err != nil || public.Host == "" || e.Request.Header.Get("Origin") != public.Scheme+"://"+public.Host {
		return omniError(e, "forbidden")
	}
	user, f := omniBrowserUser(e)
	if f != nil {
		return omniWriteError(e, f)
	}
	if user.GetString("role") == "readonly" {
		return omniError(e, "forbidden")
	}
	raw, err := io.ReadAll(io.LimitReader(e.Request.Body, omniBodyLimit+1))
	var a map[string]any
	if err != nil || len(raw) > omniBodyLimit || json.Unmarshal(raw, &a) != nil || !omniV7KnownKeys(a, "kind", "to", "parts", "request_id", "project", "repo", "title") {
		return omniError(e, "invalid_request")
	}
	to, requestID := omniArgString(a, "to"), omniArgString(a, "request_id")
	if !omniArgUUID(requestID) || !(strings.HasPrefix(to, "@") || strings.HasPrefix(to, "#")) {
		return omniError(e, "invalid_request")
	}
	if project, ok := a["project"]; ok && !omniArgID(project) {
		return omniError(e, "invalid_request")
	}
	if repo, ok := a["repo"]; ok && !omniMatch(omniRepoKey)(repo) {
		return omniError(e, "invalid_request")
	}
	kind := omniArgString(a, "kind")
	if kind != "message" && kind != "request" || kind == "request" && (!strings.HasPrefix(to, "@") || !omniArgTitle(a["title"])) || kind == "message" && a["title"] != nil {
		return omniError(e, "invalid_request")
	}
	input, ok := a["parts"].([]any)
	if !ok || len(input) < 1 || len(input) > 25 {
		return omniError(e, "invalid_request")
	}
	if f := omniV7Scan(a, nil); f != nil {
		return omniWriteError(e, f)
	}
	parts := make([]map[string]any, 0, len(input))
	texts := make([]string, 0, len(input))
	for _, v := range input {
		p, ok := v.(map[string]any)
		if !ok || !omniV7KnownKeys(p, "type", "text") || !omniArgBody(p["text"]) {
			return omniError(e, "invalid_request")
		}
		provenance := "direct_human"
		switch p["type"] {
		case "quote":
			provenance = "data"
		case "text":
		default:
			return omniError(e, "invalid_request")
		}
		text := omniArgString(p, "text")
		parts = append(parts, omniTextPart(text, provenance))
		texts = append(texts, text)
	}
	body := strings.Join(texts, "\n\n")
	if len(body) > omniMessageBodyLimit {
		return omniError(e, "invalid_request")
	}
	var result map[string]any
	err = e.App.RunInTransaction(func(tx core.App) error {
		if f := directoryCheckBrowserWrite(e, tx, user); f != nil {
			return f
		}
		project := omniArgString(a, "project")
		repo, f := omniProjectRepo(tx, project, omniArgString(a, "repo"), "")
		if f != nil {
			return f
		}
		s := omniScope{app: tx, user: user}
		params := dbx.Params{"owner": user.Id, "key": requestID}
		var saved struct {
			Table string `db:"collection"`
			ID    string `db:"item"`
		}
		err := tx.DB().NewQuery(`SELECT collection,item FROM mm_v7_composed WHERE owner = {:owner} AND request_id = {:key}`).Bind(params).One(&saved)
		if err == nil {
			r, err := tx.FindRecordById(saved.Table, saved.ID)
			if errors.Is(err, sql.ErrNoRows) {
				return omniFail("not_found")
			}
			if err != nil {
				return err
			}
			if saved.Table == "mm_chat_messages" {
				result = map[string]any{"id": r.Id, "delivery": omniChatResponse(tx, r, nil)["delivery"]}
				return nil
			}
			target, err := omniFindInboxSession(tx, r.GetString("to_value"), r.GetString("project"), time.Now())
			if err != nil {
				return err
			}
			result = map[string]any{"id": r.Id, "delivery": omniDelivery(target, time.Now())}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		target, f := omniResolve(s, to)
		if f != nil {
			return omniFail(f.Code)
		}
		metadata := &omniV7Metadata{parts: parts, room: project, repo: repo}
		if kind == "message" {
			author := omniChatAuthor{user: user, kind: "human", project: project, v7: metadata}
			posted, f := omniChatPostTx(tx, author, omniChatAddress(target), to, body, requestID, "", "", nil)
			if f != nil {
				return f
			}
			saved.Table, saved.ID = "mm_chat_messages", omniArgString(posted, "message_id")
			result = map[string]any{"id": saved.ID, "delivery": posted["delivery"]}
		} else {
			now := time.Now()
			winner, err := omniFindInboxSession(tx, target.user.Id, project, now)
			if err != nil {
				return err
			}
			recent, err := tx.CountRecords("mm_requests", dbx.HashExp{"from_owner": user.Id}, dbx.NewExp("created > {:from}", dbx.Params{"from": omniDate(now.Add(-time.Minute))}))
			if err != nil {
				return err
			}
			if recent >= omniChatPostsPerMin {
				return omniFail("rate_limited")
			}
			c, err := tx.FindCollectionByNameOrId("mm_requests")
			if err != nil {
				return err
			}
			r := core.NewRecord(c)
			// Legacy request rows require a UUID for the source. This namespace is
			// stable per browser actor, with no corresponding presence or device.
			browser := uuid.NewSHA1(uuid.NameSpaceURL, []byte("megamind:"+Tenant()+":browser:"+user.Id)).String()
			for field, value := range map[string]any{"from_session": browser, "from_owner": user.Id, "from_owner_name": omniOwnerName(user), "from_via": "device",
				"to_kind": "actor", "to_value": target.user.Id, "to_owner": target.user.Id, "project": project, "title": a["title"], "body": body, "status": "sent", "request_id": requestID,
				"expires_at": now.Add(omniRequestTTL), "updated_at": now, "browser_origin": true} {
				r.Set(field, value)
			}
			omniStoreV7Metadata(r, metadata)
			if err := tx.Save(r); err != nil {
				return err
			}
			saved.Table, saved.ID = "mm_requests", r.Id
			result = map[string]any{"id": r.Id, "delivery": omniDelivery(winner, now)}
		}
		params["table"], params["item"] = saved.Table, saved.ID
		_, err = tx.DB().NewQuery(`INSERT INTO mm_v7_composed(owner,request_id,collection,item) VALUES ({:owner},{:key},{:table},{:item})`).Bind(params).Execute()
		return err
	})
	if err != nil {
		return omniWriteError(e, omniCommandError(err))
	}
	return e.JSON(200, result)
}
