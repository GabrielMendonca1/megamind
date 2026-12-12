package agentfiles

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

const fixtureAccount = "acc_abcdefghijklmnopqrst"

// testdata/*.json were produced by Node's JSON.stringify with the same
// expressions as the App's company-files.ts (see testdata/README.md).
func TestCompanyJSONMatchesJSONStringify(t *testing.T) {
	want, err := os.ReadFile("testdata/company.json")
	if err != nil {
		t.Fatal(err)
	}
	c := Company{
		Slug:      "arca",
		Name:      "ARCA \"Labs\" <&> é 中 \u2028\u2029 \t\n\u0001\u007f \\ / 😀",
		MCPURL:    "https://hub.example/api/local-arca/mcp",
		EventsURL: "https://hub.example/api/local-arca/events",
	}
	got, err := CompanyJSON(fixtureAccount, c, "/Users/x/.config/megamind/accounts/acc_abcdefghijklmnopqrst/companies/arca.token")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("bytes differ\n got %q\nwant %q", got, want)
	}
}

func TestActiveMarkersMatchJSONStringify(t *testing.T) {
	root := t.TempDir()
	f := &Files{Root: root, Protect: func(p string) error { return os.MkdirAll(p, 0o700) }}
	for file, marker := range map[string]Active{
		"active-account.json":    {Account: fixtureAccount},
		"active-signed-out.json": {SignedOut: true},
		"active-personal.json":   {Personal: true},
	} {
		if err := f.Activate(marker); err != nil {
			t.Fatal(err)
		}
		want, _ := os.ReadFile(filepath.Join("testdata", file))
		got, _ := os.ReadFile(filepath.Join(root, "active.json"))
		if string(got) != string(want) {
			t.Fatalf("%s: got %q want %q", file, got, want)
		}
	}
}

// agentProfiles ports appCompanies() from the Agent's
// extensions/megamind/profile.ts: the checks a file must pass to be loaded.
func agentProfiles(t *testing.T, root string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "active.json"))
	if err != nil {
		t.Fatalf("active.json: %v", err)
	}
	var active map[string]any
	if json.Unmarshal(data, &active) != nil {
		return nil
	}
	account, _ := active["account"].(string)
	if active["signed_out"] == true || active["personal"] == true || !regexp.MustCompile(`^acc_[a-z2-7]{20}$`).MatchString(account) {
		return nil
	}
	accounts := filepath.Join(root, "accounts")
	dir := filepath.Join(accounts, account, "companies")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var slugs []string
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		slug := strings.TrimSuffix(e.Name(), ".json")
		if !ValidSlug(slug) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var cfg map[string]any
		if json.Unmarshal(raw, &cfg) != nil {
			continue
		}
		name, _ := cfg["name"].(string)
		token, _ := cfg["token_file"].(string)
		_, mcpOK := cfg["mcp_url"].(string)
		_, eventsOK := cfg["events_url"].(string)
		rel, relErr := filepath.Rel(filepath.Join(accounts, account), token)
		if cfg["account"] != account || cfg["slug"] != slug || strings.TrimSpace(name) == "" || !mcpOK || !eventsOK ||
			!filepath.IsAbs(token) || relErr != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		bearer, err := os.ReadFile(token)
		if err != nil || strings.TrimSpace(string(bearer)) == "" {
			continue
		}
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	return slugs
}

func TestAgentReaderAcceptsWrittenFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".config", "megamind")
	f := New(root)
	for _, slug := range []string{"lumen", "arca-test"} {
		c := Company{Slug: slug, Name: strings.ToUpper(slug), MCPURL: "https://h/api/" + slug + "/mcp", EventsURL: "https://h/api/" + slug + "/events"}
		if err := f.Write(fixtureAccount, c, "bearer-"+slug); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Activate(Active{Account: fixtureAccount}); err != nil {
		t.Fatal(err)
	}
	if got := agentProfiles(t, root); strings.Join(got, ",") != "arca-test,lumen" {
		t.Fatalf("agent sees %v", got)
	}
	token, _ := os.ReadFile(f.TokenPath(fixtureAccount, "lumen"))
	if string(token) != "bearer-lumen\n" {
		t.Fatalf("token file %q", token)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{f.ConfigPath(fixtureAccount, "lumen"), f.TokenPath(fixtureAccount, "lumen")} {
			if info, _ := os.Stat(p); info.Mode().Perm() != 0o600 {
				t.Fatalf("%s mode %v", p, info.Mode())
			}
		}
		for _, p := range []string{root, filepath.Join(root, "accounts"), f.CompanyDir(fixtureAccount)} {
			if info, _ := os.Stat(p); info.Mode().Perm() != 0o700 {
				t.Fatalf("%s mode %v", p, info.Mode())
			}
		}
	}
	if err := f.Remove(fixtureAccount, "arca-test"); err != nil {
		t.Fatal(err)
	}
	if got := agentProfiles(t, root); strings.Join(got, ",") != "lumen" {
		t.Fatalf("after removal agent sees %v", got)
	}
	if _, err := os.Stat(f.TokenPath(fixtureAccount, "arca-test")); !os.IsNotExist(err) {
		t.Fatal("token survived removal")
	}
	if err := f.Activate(Active{SignedOut: true}); err != nil {
		t.Fatal(err)
	}
	if got := agentProfiles(t, root); len(got) != 0 {
		t.Fatalf("signed out agent sees %v", got)
	}
}

func TestWriteRefusesBadInput(t *testing.T) {
	f := New(t.TempDir())
	good := Company{Slug: "lumen", Name: "Lumen", MCPURL: "https://h/mcp", EventsURL: "https://h/events"}
	for _, tc := range []struct {
		account, bearer string
		c               Company
	}{
		{"acc_ABCDEFGHIJKLMNOPQRST", "b", good},
		{fixtureAccount, "", good},
		{fixtureAccount, "a\nb", good},
		{fixtureAccount, "b", Company{Slug: "api", Name: "x"}},
		{fixtureAccount, "b", Company{Slug: "lumen", Name: " "}},
	} {
		if err := f.Write(tc.account, tc.c, tc.bearer); err == nil {
			t.Fatalf("accepted %+v", tc)
		}
	}
}
