package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"megamind/node/internal/fake"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

// moved is the computer of a person on mm 0.5.0 on the day of the move: the
// old site is gone, lumen and omni have servers of their own, which started
// as copies of its sign-ins and keep the computers they knew.
type moved struct {
	*harness
	old, a, b       *fake.Server
	folder, session string
	device          string // in the personal area
}

func newMoved(t *testing.T) *moved {
	t.Helper()
	m := &moved{old: newSite(t), a: newSite(t), b: fake.New(), folder: t.TempDir(), session: uuid4(), device: randomHex(16)}
	t.Cleanup(m.b.Close)
	m.b.Names["omni"] = "Omni"
	m.a.Members[accA], m.b.Members[accA] = []string{"lumen"}, []string{"omni"}
	m.harness = newHarness(t, m.old, accA)
	token := m.old.Issue(accA)
	m.a.Copy(m.old)
	m.b.Copy(m.old)
	m.old.Down = 503
	company := func(row map[string]string) (c remote.Company) {
		raw, _ := json.Marshal(row)
		_ = json.Unmarshal(raw, &c)
		return
	}
	lumen, omni := company(m.a.Row("lumen")), company(m.b.Row("omni"))
	device := func(site *fake.Server, c remote.Company) map[string]any {
		bearer, _ := remote.NewBearer()
		if err := m.vault.Set(deviceKey(accA, c.Slug), bearer); err != nil {
			t.Fatal(err)
		}
		return map[string]any{"company": c, "device_id": site.Enroll(accA, c.Slug, bearer).ID, "user": "u", "role": "creator", "session": m.session, "created": "2026-12-20T10:00:00Z"}
	}
	m.write(t, map[string]any{"version": 1, "site": m.old.URL, "active": accA, "pending": []any{}, "accounts": map[string]any{accA: map[string]any{
		"identity": map[string]string{"id": accA, "email": "ana@example.test", "name": "Ana"}, "signed_in": true, "personal_device": m.device,
		"companies": []remote.Company{lumen, omni}, "devices": map[string]any{"lumen": device(m.a, lumen), "omni": device(m.b, omni)},
		"prefs": map[string]any{"omni": map[string]any{"auto_open": "all", "projects": map[string]string{"plan": m.folder}, "dirty": false}},
	}}})
	if err := m.vault.Set(key050(accA), token); err != nil {
		t.Fatal(err)
	}
	m.start(t)
	return m
}

func (m *moved) write(t *testing.T, state map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(state)
	if err := os.WriteFile(m.e.opt.Layout.StateFile(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// start is a new process of mm on the same files.
func (m *moved) start(t *testing.T) {
	t.Helper()
	opt := m.e.opt
	opt.Site = ""
	e, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	m.e = e
}

func (m *moved) sync(t *testing.T) {
	t.Helper()
	if err := m.e.SyncNow(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// kept: same computers, session files and folders, nothing registered or revoked.
func (m *moved) kept(t *testing.T) {
	t.Helper()
	for _, s := range []*fake.Server{m.a, m.b} {
		if s.Count("register") != 0 || locked(s, func() int { return len(s.Revokes) + s.Reused }) != 0 {
			t.Fatalf("%s: registered %d, revoked %v, reused %d", s.URL, s.Count("register"), s.Revokes, s.Reused)
		}
	}
	list := m.e.Companies()
	if len(list) != 2 || !list[0].Enrolled || !list[1].Enrolled || list[1].Projects["plan"] != m.folder || list[1].AutoOpen != "all" {
		t.Fatalf("companies %+v", list)
	}
	if m.e.st.Accounts[accA].Devices["omni"].Session != m.session {
		t.Fatal("another desktop session")
	}
}

func (m *moved) hasOld() bool {
	_, err := m.vault.Get(key050(accA))
	return !errors.Is(err, vault.ErrNotFound)
}

func TestFrom050TwoCompaniesWithServersOfTheirOwn(t *testing.T) {
	m := newMoved(t)
	if st := m.e.Status(); !st.SignedIn || len(st.Servers) != 2 || st.Home != "" {
		t.Fatalf("before the first sync: %+v", st)
	}
	m.sync(t)
	m.kept(t)
	st := m.e.Status()
	if len(st.Servers) != 2 || st.Servers[0].Site != m.a.URL || st.Servers[1].Site != m.b.URL || st.Servers[1].Account.ID != accA {
		t.Fatalf("%+v", st.Servers)
	}
	tokens := map[string]bool{}
	for _, s := range st.Servers {
		token, err := m.vault.Get(refreshKey(accA, s.Site))
		if err != nil || !s.SignedIn || s.Error != "" {
			t.Fatalf("%+v %v", s, err)
		}
		tokens[token] = true
	}
	if len(tokens) != 2 || m.hasOld() {
		t.Fatalf("%d tokens, the old one kept: %v", len(tokens), m.hasOld())
	}
	// From here on it is an ordinary account: another start, more refreshes.
	m.start(t)
	m.a.Lock(m.a.ExpireAllAccess)
	m.sync(t)
	m.kept(t)
	if n := locked(m.old, func() int { return len(m.old.Seen) }); n != 0 {
		t.Fatalf("asked the old site %d times", n)
	}
	// And a company at another address than its server is refused as always.
	m.a.Lock(func() { m.a.Rows = func(string) []map[string]string { return []map[string]string{m.b.Row("omni")} } })
	m.sync(t)
	m.kept(t)
	if v := m.serverView(m.a.URL); !strings.Contains(v.Error, "address") {
		t.Fatalf("%+v", v)
	}
}

// Both servers may still list both companies: each keeps the one it had.
func TestFrom050CopiesThatListBoth(t *testing.T) {
	m := newMoved(t)
	m.a.Names["omni"], m.b.Names["lumen"] = "Omni", "Lumen"
	m.a.Members[accA], m.b.Members[accA] = []string{"lumen", "omni"}, []string{"lumen", "omni"}
	m.sync(t)
	m.kept(t)
	for slug, site := range map[string]*fake.Server{"lumen": m.a, "omni": m.b} {
		if got := m.companyFile(accA, slug)["mcp_url"]; got != site.URL+"/api/"+slug+"/mcp" {
			t.Fatalf("%s moved to %s", slug, got)
		}
	}
}

func TestFrom050OneServerUnreachable(t *testing.T) {
	m := newMoved(t)
	m.b.Lock(func() { m.b.Down = 503 })
	m.sync(t)
	m.kept(t)
	if a, b := m.serverView(m.a.URL), m.serverView(m.b.URL); a.Error != "" || !b.SignedIn || b.Error == "" || !m.hasOld() {
		t.Fatalf("%+v %+v, old token kept %v", a, b, m.hasOld())
	}
	// Interrupted here: the next process goes on, and does not give the old
	// token to the first server again.
	m.start(t)
	m.sync(t)
	m.b.Lock(func() { m.b.Down = 0 })
	m.start(t)
	m.sync(t)
	m.kept(t)
	if v := m.serverView(m.b.URL); v.Error != "" || m.hasOld() {
		t.Fatalf("%+v, old token kept %v", v, m.hasOld())
	}
}

// The process died after a server's own token was stored and before mm wrote
// that down.
func TestFrom050InterruptedBeforeSaving(t *testing.T) {
	m := newMoved(t)
	before, err := os.ReadFile(m.e.opt.Layout.StateFile())
	if err != nil {
		t.Fatal(err)
	}
	old, _ := m.vault.Get(key050(accA))
	m.sync(t)
	if err := os.WriteFile(m.e.opt.Layout.StateFile(), before, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.vault.Set(key050(accA), old); err != nil {
		t.Fatal(err)
	}
	m.start(t)
	m.sync(t)
	m.kept(t)
	if m.hasOld() {
		t.Fatal("the old token stays")
	}
}

func TestFrom050OneServerRefuses(t *testing.T) {
	m := newMoved(t)
	m.b.Lock(func() { m.b.TokenStatus = 400 })
	m.sync(t)
	m.kept(t)
	a, b := m.serverView(m.a.URL), m.serverView(m.b.URL)
	if !a.SignedIn || a.Error != "" || b.SignedIn || !strings.Contains(b.Error, "mm login "+m.b.URL) || m.hasOld() {
		t.Fatalf("%+v %+v", a, b)
	}
	if m.companyFile(accA, "omni") == nil && m.e.Companies()[1].DeviceID == "" {
		t.Fatal("the company is gone")
	}
	m.b.Lock(func() { m.b.TokenStatus = 0 })
	m.loginAt(m.b, accA)
	m.kept(t)
	if st := m.e.Status(); st.Account.ID != accA || len(st.Servers) != 2 || !st.Servers[1].SignedIn {
		t.Fatalf("%+v", st)
	}
}

// The home is the one server that knows this computer's personal area.
func TestFrom050Home(t *testing.T) {
	know := func(s *fake.Server, device string) {
		s.PersonalReports = map[string]map[string]any{accA + "/" + device: {"sessions": []any{}}}
	}
	for _, tc := range []struct {
		name  string
		setup func(m *moved)
		want  func(m *moved) string
	}{
		{"one knows", func(m *moved) { know(m.b, m.device) }, func(m *moved) string { return m.b.URL }},
		{"both know", func(m *moved) { know(m.a, m.device); know(m.b, m.device) }, func(*moved) string { return "" }},
		{"none knows", func(m *moved) { know(m.a, "another-computer") }, func(*moved) string { return "" }},
		{"one refuses, the other knows", func(m *moved) { know(m.a, m.device); m.b.TokenStatus = 400 }, func(m *moved) string { return m.a.URL }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMoved(t)
			tc.setup(m)
			m.sync(t)
			if got, want := m.e.Status().Home, tc.want(m); got != want {
				t.Fatalf("home %q, want %q", got, want)
			}
		})
	}
	t.Run("waits for the one that does not answer", func(t *testing.T) {
		m := newMoved(t)
		know(m.a, m.device)
		m.b.Lock(func() { m.b.Down = 503 })
		m.sync(t)
		if got := m.e.Status().Home; got != "" {
			t.Fatalf("guessed %q", got)
		}
		m.b.Lock(func() { m.b.Down = 0 })
		m.start(t)
		m.sync(t)
		if got := m.e.Status().Home; got != m.a.URL {
			t.Fatalf("home %q", got)
		}
	})
	t.Run("the person chose first", func(t *testing.T) {
		m := newMoved(t)
		know(m.a, m.device)
		m.b.Lock(func() { m.b.Down = 503 })
		m.sync(t)
		if err := m.e.SetHome(context.Background(), m.b.URL); err != nil {
			t.Fatal(err)
		}
		m.b.Lock(func() { m.b.Down = 0 })
		m.sync(t)
		if got := m.e.Status().Home; got != m.b.URL {
			t.Fatalf("home %q", got)
		}
	})
}

// mm 0.5.0 on one server that is also the site. It is the home only if it
// already has this computer's personal sessions.
func TestFrom050OneServer(t *testing.T) {
	for _, known := range []bool{true, false} {
		testFrom050OneServer(t, known)
	}
}

func testFrom050OneServer(t *testing.T, known bool) {
	m := newMoved(t)
	home := ""
	if known {
		home = m.a.URL
		m.a.PersonalReports = map[string]map[string]any{accA + "/" + m.device: {"sessions": []any{}}}
	}
	raw, _ := os.ReadFile(m.e.opt.Layout.StateFile())
	var state map[string]any
	_ = json.Unmarshal(raw, &state)
	account := state["accounts"].(map[string]any)[accA].(map[string]any)
	account["companies"] = account["companies"].([]any)[:1]
	delete(account["devices"].(map[string]any), "omni")
	state["site"] = m.a.URL
	m.write(t, state)
	m.start(t)
	m.sync(t)
	st := m.e.Status()
	if !st.SignedIn || len(st.Servers) != 1 || st.Site != m.a.URL || st.Home != home || m.hasOld() || m.a.Count("register") != 0 {
		t.Fatalf("%+v", st)
	}
	if m.e.st.Accounts[accA].PersonalDevice != m.device {
		t.Fatal("another computer in the personal area")
	}
	if got := m.slugs(); !slices.Equal(got, []string{"lumen"}) {
		t.Fatalf("%v", got)
	}
}

// Somebody who had signed out, or never had a company, stays so.
func TestFrom050SignedOut(t *testing.T) {
	m := newMoved(t)
	m.write(t, map[string]any{"version": 1, "site": m.a.URL, "accounts": map[string]any{accA: map[string]any{
		"identity": map[string]string{"id": accA}, "signed_in": false, "companies": []any{}, "devices": map[string]any{},
		"prefs": map[string]any{"lumen": map[string]any{"auto_open": "all", "projects": map[string]string{"site": m.folder}}}}}})
	m.start(t)
	if st := m.e.Status(); st.SignedIn || st.Site != m.a.URL {
		t.Fatalf("%+v", st)
	}
	m.loginAt(m.a, accA)
	if st := m.e.Status(); st.Account.ID != accA || st.Home != "" || m.e.Companies()[0].Projects["site"] != m.folder {
		t.Fatalf("%+v %+v", st, m.e.Companies())
	}
}
