//go:build testing

package megamind_test

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/henrygd/beszel/internal/migrations"
	beszelTests "github.com/henrygd/beszel/internal/tests"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

// The items data migration on a real database of the old schema (main
// eb6e873). testdata/old-hub-eb6e873.tar.gz was written by the old hub's own
// tools (testdata/old_hub_fixture_test.go.txt, run in an eb6e873 worktree);
// MEGAMIND_ITEMS_FIXTURES adds more old data dirs (colon separated), e.g. the
// hub dirs kept by the old e2e guarantees and contract runs.
func TestItemsMigration(t *testing.T) {
	fixture := untarFixture(t, "testdata/old-hub-eb6e873.tar.gz")
	renewFixture(t, fixture)
	dirs := []string{fixture}
	for _, extra := range strings.Split(os.Getenv("MEGAMIND_ITEMS_FIXTURES"), ":") {
		if extra != "" {
			dirs = append(dirs, extra)
		}
	}
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			copied := t.TempDir()
			require.NoError(t, os.CopyFS(copied, os.DirFS(dir)))
			checkItemsMigration(t, copied)
		})
	}
}

// renewFixture moves the deadlines the fixture had open when it was written
// (2026-12-20 16:37 UTC) to the same distance from now: its asks last a day.
func renewFixture(t *testing.T, dir string) {
	t.Helper()
	db, err := dbx.Open("sqlite", filepath.Join(dir, "data.db"))
	require.NoError(t, err)
	defer db.Close()
	for _, table := range []string{"mm_requests", "mm_messages", "mm_chat_messages"} {
		_, err := db.NewQuery("UPDATE " + table + ` SET expires_at = strftime('%Y-%m-%d %H:%M:%fZ',
 julianday(expires_at) + julianday('now') - julianday('2026-12-20 16:37:17')) WHERE expires_at > '2026-12-20 16:37:17'`).Execute()
		require.NoError(t, err)
	}
}

func untarFixture(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	dir := t.TempDir()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		target := filepath.Join(dir, filepath.Clean(h.Name))
		if h.Typeflag == tar.TypeDir {
			require.NoError(t, os.MkdirAll(target, 0o755))
			continue
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		out, err := os.Create(target)
		require.NoError(t, err)
		_, err = io.Copy(out, tr)
		require.NoError(t, err)
		require.NoError(t, out.Close())
	}
	return dir
}

type oldFacts struct {
	counts   map[string]int
	requests []dbx.NullStringMap
	messages []dbx.NullStringMap
	chats    []dbx.NullStringMap
	wakes    []dbx.NullStringMap
	claims   []dbx.NullStringMap
	files    map[string][]string // record id -> stored names
	maxSeq   int64
}

// readOld reads the facts of the old database before the new hub touches it.
func readOld(t *testing.T, dir string) oldFacts {
	t.Helper()
	db, err := dbx.Open("sqlite", filepath.Join(dir, "data.db"))
	require.NoError(t, err)
	defer db.Close()
	facts := oldFacts{counts: map[string]int{}, files: map[string][]string{}}
	for _, table := range []string{"mm_requests", "mm_messages", "mm_chat_messages", "mm_chat_wakes", "mm_handoffs", "mm_board", "mm_claims", "mm_event_log"} {
		var n int
		require.NoError(t, db.NewQuery("SELECT count(*) FROM "+table).Row(&n))
		facts.counts[table] = n
	}
	var approvals int
	require.NoError(t, db.NewQuery("SELECT count(*) FROM mm_approvals").Row(&approvals))
	facts.counts["mm_approvals"] = approvals
	var tasks int
	require.NoError(t, db.NewQuery("SELECT count(*) FROM mm_requests WHERE board_state != ''").Row(&tasks))
	facts.counts["mm_requests.tasks_skipped"] = tasks
	all := func(q string) []dbx.NullStringMap {
		rows := []dbx.NullStringMap{}
		require.NoError(t, db.NewQuery(q).All(&rows))
		return rows
	}
	facts.requests = all("SELECT * FROM mm_requests WHERE board_state = ''")
	facts.messages = all("SELECT * FROM mm_messages")
	facts.chats = all("SELECT * FROM mm_chat_messages")
	facts.wakes = all("SELECT w.*, m.channel AS channel FROM mm_chat_wakes w JOIN mm_chat_messages m ON m.id = w.message")
	facts.claims = all("SELECT * FROM mm_claims")
	for _, table := range []string{"mm_messages", "mm_requests", "mm_chat_messages"} {
		for _, r := range all("SELECT id, attachments FROM " + table + " WHERE attachments NOT IN ('', '[]')") {
			var names []string
			require.NoError(t, json.Unmarshal([]byte(r["attachments"].String), &names))
			facts.files[r["id"].String] = names
		}
	}
	_ = db.NewQuery("SELECT COALESCE(MAX(seq),0) FROM mm_event_log").Row(&facts.maxSeq)
	return facts
}

func ns(r dbx.NullStringMap, k string) string { return r[k].String }

func checkItemsMigration(t *testing.T, dir string) {
	old := readOld(t, dir)
	app := beszelTests.Open(t, dir, nil) // runs the migrations: baseline (a no-op here), then 0002_items

	// The row-count report.
	report := migrations.LastItemsReport
	require.NotNil(t, report, "the conversion ran")
	require.Equal(t, old.counts["mm_approvals"], report["mm_approvals_dropped"])
	require.Zero(t, report["files_missing"])
	for _, table := range []string{"mm_requests", "mm_messages", "mm_chat_messages", "mm_chat_wakes", "mm_handoffs", "mm_board", "mm_claims", "mm_event_log", "mm_requests.tasks_skipped"} {
		require.Equal(t, old.counts[table], report[table], table)
	}
	var items int
	require.NoError(t, app.DB().NewQuery("SELECT count(*) FROM items").Row(&items))
	require.Equal(t, report["items"], items)
	converted := old.counts["mm_requests"] - old.counts["mm_requests.tasks_skipped"] + old.counts["mm_messages"] + old.counts["mm_chat_messages"] +
		old.counts["mm_handoffs"] + old.counts["mm_board"] + old.counts["mm_claims"] + report["answers_unread"]
	require.Equal(t, converted, items, "every row is one item (plus the unseen answers)")
	// The old tables are gone.
	for _, table := range []string{"mm_requests", "mm_messages", "mm_chat_messages", "mm_chat_wakes", "mm_approvals", "mm_handoffs", "mm_board", "mm_claims", "mm_space_passes",
		"mm_person_inbox", "mm_inbox_intake", "mm_inbox_notified", "mm_person_ttl", "mm_v7_cutover", "mm_event_log", "systems", "alerts"} {
		var n int
		require.NoError(t, app.DB().NewQuery("SELECT count(*) FROM sqlite_master WHERE name = {:n}").Bind(dbx.Params{"n": table}).Row(&n))
		require.Zero(t, n, table)
	}

	states := map[string]string{"sent": "open"}
	unread := func(id, person string) bool {
		return megamind.ReceiptReadForTest(app, id, person) == ""
	}
	// Every ask: same id, state, address, author and read state; an answer
	// its asker had not seen is an unread answer item for the asking session.
	for _, r := range old.requests {
		it, err := app.FindRecordById("items", ns(r, "id"))
		require.NoError(t, err)
		require.Equal(t, "ask", it.GetString("kind"))
		want := ns(r, "status")
		if s, ok := states[want]; ok {
			want = s
		}
		require.Equal(t, want, it.GetString("state"), it.Id)
		require.Equal(t, ns(r, "from_owner"), it.GetString("from_person"))
		require.Equal(t, ns(r, "title"), it.GetString("title"))
		require.Equal(t, ns(r, "result"), it.GetString("result"))
		checkAddress(t, it, ns(r, "to_kind"), ns(r, "to_value"))
		require.Equal(t, ns(r, "acked_at") == "", unread(it.Id, it.GetString("to_person")), "read state of %s", it.Id)
		if ns(r, "status") != "sent" && ns(r, "notified_status") != ns(r, "status") && ns(r, "from_session") != "" && ns(r, "browser_origin") != "1" && ns(r, "browser_origin") != "true" {
			answer, err := app.FindFirstRecordByFilter("items", "reply_to = {:id} && to_session = {:s}", dbx.Params{"id": it.Id, "s": ns(r, "from_session")})
			require.NoError(t, err, "the unseen answer of %s", it.Id)
			require.True(t, unread(answer.Id, ns(r, "from_owner")))
		}
	}
	for _, r := range old.messages {
		it, err := app.FindRecordById("items", ns(r, "id"))
		require.NoError(t, err)
		require.Equal(t, "message", it.GetString("kind"))
		require.Empty(t, it.GetString("place"))
		require.Equal(t, ns(r, "body"), it.GetString("body"))
		checkAddress(t, it, ns(r, "to_kind"), ns(r, "to_value"))
		require.Equal(t, ns(r, "acked_at") == "", unread(it.Id, it.GetString("to_person")), "read state of %s", it.Id)
	}
	for _, r := range old.chats {
		it, err := app.FindRecordById("items", ns(r, "id"))
		require.NoError(t, err)
		place := ns(r, "channel")
		if space := ns(r, "space"); space != "" {
			place = "space:" + space
		}
		if ns(r, "room_id") != "" && place == megamind.Tenant(app) {
			require.True(t, strings.HasPrefix(it.GetString("place"), "private:"), "a private room's post moves to its room")
		} else {
			require.Equal(t, place, it.GetString("place"))
		}
		require.Equal(t, ns(r, "author"), it.GetString("from_person"))
	}
	for _, w := range old.wakes {
		if ns(w, "digest") == "1" || ns(w, "digest") == "true" || ns(w, "recipient") == "" {
			continue
		}
		require.Equal(t, ns(w, "acked_at") == "", unread(ns(w, "message"), ns(w, "recipient")), "wake %s", ns(w, "id"))
	}
	for _, r := range old.claims {
		it, err := app.FindRecordById("items", ns(r, "id"))
		require.NoError(t, err)
		require.Equal(t, map[string]string{"live": "open", "released": "done", "taken_over": "cancelled"}[ns(r, "state")], it.GetString("state"))
	}
	// Every file is on its item.
	fsys, err := app.NewFilesystem()
	require.NoError(t, err)
	defer fsys.Close()
	for id, names := range old.files {
		it, err := app.FindRecordById("items", id)
		require.NoError(t, err)
		for _, name := range names {
			ok, err := fsys.Exists(it.BaseFilesPath() + "/" + name)
			require.NoError(t, err)
			require.True(t, ok, "file %s of %s", name, id)
		}
	}
	// The broker's cursors stay valid: the event sequence goes on.
	var head int64
	require.NoError(t, app.DB().NewQuery("SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'events'),0)").Row(&head))
	require.GreaterOrEqual(t, head, old.maxSeq)
	// Idempotent: running the migrations again changes nothing.
	require.NoError(t, app.RunAllMigrations())
	var again int
	require.NoError(t, app.DB().NewQuery("SELECT count(*) FROM items").Row(&again))
	require.Equal(t, items, again)

	// The routing guarantees hold for the migrated items, read through the
	// new hub's own tools (the fixture's device tokens).
	raw, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	if err != nil {
		return // an e2e data dir: no device tokens to read with
	}
	var fx map[string]string
	require.NoError(t, json.Unmarshal(raw, &fx))
	a := omniTestAPIOn(t, app)
	// Bob's mainframe session gets, once: the unread direct message, the open
	// asks addressed to it, the person ask and DM it holds the lease of; never
	// the read message nor what was answered.
	bobPage := a.take(t, fx["bob"], fx["s2"])
	ids := map[string]bool{}
	for _, item := range bobPage {
		ids[item["id"].(string)] = true
	}
	require.True(t, ids[fx["unread"]], "the unread direct message: %v", bobPage)
	require.True(t, ids[fx["open"]], "the open ask")
	require.False(t, ids[fx["accepted"]], "an ask its session accepted was taken")
	require.True(t, ids[fx["person"]], "the person ask whose lease bob's mainframe session held")
	require.False(t, ids[fx["read"]], "a read message never comes back")
	require.False(t, ids[fx["done"]], "an answered ask is not offered again")
	require.Empty(t, pageItems(a.inbox(t, fx["bob"], fx["s2"])), "delivered once")
	// Bob's session in another project never gets the mainframe items.
	for _, item := range pageItems(a.inbox(t, fx["bob"], fx["s3"])) {
		require.NotEqual(t, "mainframe", item["project"], "%v", item)
	}
	// Alice's asking session gets the answers she had not seen.
	alicePage := a.take(t, fx["alice"], fx["s1"])
	answers := map[string]string{}
	for _, item := range alicePage {
		if item["kind"] == "reply" {
			answers[item["id"].(string)] = item["ask"].(map[string]any)["status"].(string)
		}
	}
	require.Equal(t, "done", answers[fx["done"]], "%v", alicePage)
	require.Equal(t, "accepted", answers[fx["accepted"]])
	require.Equal(t, "expired", answers[fx["expired"]])
	// The ended session's item moves to its heir after the hour (the rehome).
	_, err = app.DB().NewQuery("UPDATE mm_agents SET last_seen = '2000-01-01 00:00:00.000Z' WHERE session_id = {:s}").Bind(dbx.Params{"s": fx["s4"]}).Execute()
	require.NoError(t, err)
	megamind.OmniRehomeForTest(app)
	heirPage := a.take(t, fx["bob"], fx["s2"])
	require.Len(t, heirPage, 1, "the ended session's message reaches its heir in mainframe: %v", heirPage)
	require.Equal(t, "for the ending session", heirPage[0]["body"])
	// A v7 board task and the approval are not carried over.
	_, err = app.FindRecordById("items", fx["task"])
	require.Error(t, err)
}

func checkAddress(t *testing.T, it *core.Record, kind, value string) {
	t.Helper()
	switch kind {
	case "session":
		require.Equal(t, value, it.GetString("to_session"), it.Id)
	case "device":
		require.Equal(t, value, it.GetString("to_device"), it.Id)
		require.Empty(t, it.GetString("to_session"))
	case "actor":
		require.Equal(t, value, it.GetString("to_person"), it.Id)
		require.Empty(t, it.GetString("to_session"))
		require.Empty(t, it.GetString("to_device"))
	}
}

// omniTestAPIOn serves a converted database (as newOmniTestAPI does). Its
// people get the membership row that moving an old hub adds (docs/one-server.md).
func omniTestAPIOn(t *testing.T, app *beszelTests.Company) *omniTestAPI {
	t.Helper()
	users, err := app.FindAllRecords("users")
	require.NoError(t, err)
	members, err := app.FindCollectionByNameOrId("mm_members")
	require.NoError(t, err)
	for i, user := range users {
		if megamind.AccountForTest(app, user.Id) != "" {
			continue
		}
		member := core.NewRecord(members)
		member.Load(map[string]any{"account": testAccount[:len(testAccount)-1] + string(rune('a'+i)), "user": user.Id, "rev": "0", "role": "creator", "state": "active"})
		require.NoError(t, app.Save(member))
	}
	user, err := app.FindAuthRecordByEmail("users", "omni-user@example.com")
	require.NoError(t, err)
	token, err := user.NewAuthToken()
	require.NoError(t, err)
	return &omniTestAPI{app: app, mux: app.Handler(), user: user, token: token}
}
