package setup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const macMM = "/Users/x/.local/bin/mm"
const windowsMM = `C:\Users\x\AppData\Local\Megamind\mm.exe`

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSetupFixtures(t *testing.T) {
	for _, tc := range []struct{ client, format, path string }{
		{"claude-code", "json", ".claude.json"}, {"codex", "toml", ".codex/config.toml"}, {"gemini", "json", ".gemini/settings.json"}, {"antigravity", "json", ".gemini/antigravity/mcp_config.json"},
	} {
		t.Run(tc.client+"/mac", func(t *testing.T) {
			testPair(t, tc.client, tc.path, macMM, fixture(t, tc.client+".before."+tc.format), fixture(t, tc.client+".after."+tc.format))
		})
		t.Run(tc.client+"/windows", func(t *testing.T) {
			// Apply the Windows command to the same before/after pair; the two
			// standalone Windows fixtures are verified separately below.
			after := fixture(t, tc.client+".after."+tc.format)
			if tc.format == "toml" {
				after = bytes.ReplaceAll(after, []byte(`"`+macMM+`"`), []byte(`'`+windowsMM+`'`))
			} else {
				after = bytes.ReplaceAll(after, []byte(macMM), []byte(strings.ReplaceAll(windowsMM, `\`, `\\`)))
			}
			testPair(t, tc.client, tc.path, windowsMM, fixture(t, tc.client+".before."+tc.format), after)
		})
	}
	t.Run("windows standalone claude-code", func(t *testing.T) {
		testPair(t, "claude-code", ".claude.json", windowsMM, nil, fixture(t, "windows.claude-code.after.json"))
	})
	t.Run("windows standalone codex", func(t *testing.T) {
		testPair(t, "codex", ".codex/config.toml", windowsMM, nil, fixture(t, "windows.codex.after.toml"))
	})
}

func testPair(t *testing.T, client, relative, command string, before, after []byte) {
	t.Helper()
	home := t.TempDir()
	file := filepath.Join(home, relative)
	if before != nil {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, before, 0640); err != nil {
			t.Fatal(err)
		}
	}
	opt := Options{FS: OSFS{}, Home: home, Command: command, Now: func() time.Time { return time.Date(2026, 12, 5, 1, 2, 3, 0, time.UTC) }}
	result, err := opt.Run(client, false)
	if err != nil || len(result) != 1 {
		t.Fatalf("result: %+v %v", result, err)
	}
	got, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(got, after) {
		t.Fatalf("%s: %v\nwant:\n%s\ngot:\n%s", file, err, after, got)
	}
	if before != nil {
		backup := file + ".megamind-bak-20261205T010203Z"
		saved, err := os.ReadFile(backup)
		if err != nil || !bytes.Equal(saved, before) || result[0].Backup != backup {
			t.Fatalf("backup: %+v %v", result, err)
		}
	} else if result[0].Backup != "" {
		t.Fatalf("unexpected backup: %v", result)
	}
	result, err = opt.Run(client, false)
	if err != nil || result[0].Action != "unchanged" || result[0].Backup != "" {
		t.Fatalf("second run: %+v %v", result, err)
	}
}

func TestDryRunAndUnreadableConfigNeverWrite(t *testing.T) {
	fs := &readOnlyFS{data: []byte(`{"other":true}`)}
	opt := Options{FS: fs, Home: t.TempDir(), Command: macMM}
	result, err := opt.Run("gemini", true)
	if err != nil || len(result) != 1 || !strings.Contains(result[0].Diff, "+  ") || fs.writes != 0 {
		t.Fatalf("dry run: %+v writes=%d err=%v", result, fs.writes, err)
	}
	for _, tc := range []struct {
		client, text string
		readErr      error
	}{
		{"gemini", `{"mcpServers":null}`, nil}, {"claude-code", `{broken`, nil}, {"codex", `[wrong`, nil}, {"codex", "broken = [", nil}, {"codex", "bad = { a = 1, 'a' = 2 }", nil}, {"codex", "x = { a.b = 1, a = 2 }", nil}, {"codex", "bad = 2026-02-31", nil}, {"codex", "bad = 9999999999999999999999", nil}, {"codex", "foo = true\n[foo]\nbar = false", nil}, {"codex", "[[mcp_servers]]\nvalue = 1", nil}, {"gemini", "", os.ErrPermission},
	} {
		fs.data, fs.err = []byte(tc.text), tc.readErr
		result, err = opt.Run(tc.client, false)
		if err == nil || !strings.Contains(err.Error(), "unreadable config") || len(result) != 1 || result[0].Action != "skipped" || fs.writes != 0 {
			t.Fatalf("invalid %s: %+v writes=%d err=%v", tc.client, result, fs.writes, err)
		}
	}
}

type readOnlyFS struct {
	data   []byte
	err    error
	writes int
}

func (f *readOnlyFS) Read(string) (Snapshot, error) {
	return Snapshot{Data: f.data, Mode: 0600, Size: int64(len(f.data))}, f.err
}
func (f *readOnlyFS) MkdirAll(string, os.FileMode) error {
	f.writes++
	return errors.New("unexpected mkdir")
}
func (f *readOnlyFS) Backup(string, []byte) error { f.writes++; return errors.New("unexpected backup") }
func (f *readOnlyFS) WriteAtomic(string, []byte, os.FileMode, func() error) error {
	f.writes++
	return errors.New("unexpected write")
}

func (f *readOnlyFS) Remove(string) error { f.writes++; return errors.New("unexpected remove") }

func TestCodexPreservesOtherTablesAroundMultilineValues(t *testing.T) {
	lead := "[profiles.fast]\r\nnotes = \"\"\"\r\n[mcp_servers.megamind]\r\nnot_a_table\r\n\"\"\"\r\n\r\n"
	other := "\r\n  # belongs with the other server\r\n[mcp_servers.other]\r\nargs = [\r\n  \"value # not a comment\", # kept\r\n]\r\n\r\n"
	before := lead + "[mcp_servers.'megamind']  # discard\r\n  # owned\r\ncommand = 'old'  # discard\r\n" + other + "[mcp_servers.megamind.env]\r\nLEGACY = 'fixture'\r\n"
	entry := "[mcp_servers.megamind]\r\ncommand = '" + windowsMM + "'\r\nargs = [\"mcp\", \"--harness\", \"codex\"]\r\nenv_vars = [\"HOME\", \"USERPROFILE\", \"MEGAMIND_HOME\"]\r\n"
	testPair(t, "codex", ".codex/config.toml", windowsMM, []byte(before), []byte(lead+entry+other))
}

func TestSetupDoesNotOverwriteConcurrentSave(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude.json")
	original := []byte(`{"other":1}`)
	edited := []byte(`{"other":2}`)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fs := &concurrentSaveFS{edit: func() {
		if err := os.WriteFile(path, edited, 0600); err != nil {
			t.Fatal(err)
		}
		// Size and mtime alone cannot detect this save.
		if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
	}}
	result, err := (Options{FS: fs, Home: home, Command: macMM}).Run("claude-code", false)
	want := "conflict: " + path + " changed while mm setup ran — close claude-code and run mm setup again"
	if err == nil || !strings.Contains(err.Error(), want) || len(result) != 1 || result[0].Backup != "" {
		t.Fatalf("result: %+v (%v)", result, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, edited) {
		t.Fatalf("concurrent file overwritten: %q (%v)", got, err)
	}
	files, err := os.ReadDir(home)
	if err != nil || len(files) != 1 {
		t.Fatalf("temporary file or backup remains: %v (%v)", files, err)
	}
}

type concurrentSaveFS struct {
	OSFS
	edit func()
}

func (f *concurrentSaveFS) WriteAtomic(path string, data []byte, mode os.FileMode, verify func() error) error {
	return f.OSFS.WriteAtomic(path, data, mode, func() error { f.edit(); return verify() })
}

func TestJSONSetupSplicesOnlyManagedSpan(t *testing.T) {
	entry := `{"command":"/Users/x/.local/bin/mm","args":["mcp","--harness","gemini"]}`
	for _, tc := range []struct{ name, before, after string }{
		{"replace compact", `{"mcpServers" : {"megamind":0 ,"other": {"data":"\u003c"} },"outer"  :[1, 2]}`, `{"mcpServers" : {"megamind":` + entry + ` ,"other": {"data":"\u003c"} },"outer"  :[1, 2]}`},
		{"insert compact", `{ "mcpServers": {"other" : [1, 2]  } } `, `{ "mcpServers": {"other" : [1, 2],"megamind" : ` + entry + `  } } `},
		{"create compact", `{"other":1e+02  }`, `{"other":1e+02,"mcpServers":{"megamind":` + entry + `}  }`},
		{"tab CRLF", "{\r\n\t\"mcpServers\": {\r\n\t\t\"megamind\": {\r\n\t\t\t\"command\":\"old\"\r\n\t\t},\r\n\t\t\"other\"  :[ 1,2 ]\r\n\t}\r\n}", "{\r\n\t\"mcpServers\": {\r\n\t\t\"megamind\": {\r\n\t\t\t\"command\": \"/Users/x/.local/bin/mm\",\r\n\t\t\t\"args\": [\r\n\t\t\t\t\"mcp\",\r\n\t\t\t\t\"--harness\",\r\n\t\t\t\t\"gemini\"\r\n\t\t\t]\r\n\t\t},\r\n\t\t\"other\"  :[ 1,2 ]\r\n\t}\r\n}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPair(t, "gemini", ".gemini/settings.json", macMM, []byte(tc.before), []byte(tc.after))
		})
	}
}

func TestSetupConflictsWhenFinalReadPathIsAtomicallyReplaced(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude.json")
	original := []byte(`{"other":1}`)
	edited := []byte(`{"other":2}`)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(home, "client-save")
	if err := os.WriteFile(replacement, edited, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	opens := 0
	fs := OSFS{open: func(name string) (configReader, error) {
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		opens++
		if opens != 2 {
			return f, nil
		}
		return &saveAfterStat{File: f, save: func() {
			// Close the old handle before replacing the pathname on Windows.
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
		}}, nil
	}}
	result, err := (Options{FS: fs, Home: home, Command: macMM}).Run("claude-code", false)
	want := "conflict: " + path + " changed while mm setup ran — close claude-code and run mm setup again"
	if err == nil || !strings.Contains(err.Error(), want) || len(result) != 1 || result[0].Backup != "" {
		t.Fatalf("result: %+v (%v)", result, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, edited) {
		t.Fatalf("replacement was overwritten: %q (%v)", got, err)
	}
	files, err := os.ReadDir(home)
	if err != nil || len(files) != 1 {
		t.Fatalf("temporary file or backup remains: %v (%v)", files, err)
	}
}

type saveAfterStat struct {
	*os.File
	save func()
}

func (f *saveAfterStat) Stat() (os.FileInfo, error) {
	info, err := f.File.Stat()
	if err == nil {
		f.save()
	}
	return info, err
}

func TestCodexKeepsLeadingTriviaOfNextTable(t *testing.T) {
	next := "  # next table, no intervening blank\r\n\r\n\t# still next table\n[mcp_servers.other]\r\ncommand = 'keep'\n"
	before := "[mcp_servers.megamind]\r\ncommand = 'old'\r\n# drop this owned comment\r\nargs = []\r\n" + next
	want := "[mcp_servers.megamind]\r\ncommand = \"" + macMM + "\"\r\nargs = [\"mcp\", \"--harness\", \"codex\"]\r\nenv_vars = [\"HOME\", \"USERPROFILE\", \"MEGAMIND_HOME\"]\r\n" + next
	testPair(t, "codex", ".codex/config.toml", macMM, []byte(before), []byte(want))
}

func TestCodexRejectsInvalidEncodingAndControls(t *testing.T) {
	for _, tc := range []struct{ name, before string }{
		{"bare CR in basic multiline", "notes = \"\"\"a\rb\"\"\"\n"},
		{"bare CR in literal multiline", "notes = '''a\rb'''\n"},
		{"bare CR in comment", "# a\rb\n"},
		{"NUL in comment", "# a\x00b\n"},
		{"vertical tab in string", "notes = 'a\x0bb'\n"},
		{"unit separator in comment", "# a\x1fb\n"},
		{"DEL in string", "notes = 'a\x7fb'\n"},
		{"invalid UTF-8", "# a\xffb\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &readOnlyFS{data: []byte(tc.before)}
			results, err := (Options{FS: fs, Home: t.TempDir(), Command: macMM}).Run("codex", false)
			if err == nil || !strings.Contains(err.Error(), "unparseable, left untouched") || results[0].Action != "skipped" || fs.writes != 0 {
				t.Fatalf("results=%+v writes=%d err=%v", results, fs.writes, err)
			}
		})
	}
}
