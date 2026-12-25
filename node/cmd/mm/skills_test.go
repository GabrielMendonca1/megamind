package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"megamind/node/internal/fake"
)

func TestSkillsCommands(t *testing.T) {
	site := fake.New()
	t.Cleanup(site.Close)
	site.Names["lumen"], site.Names["omni"] = "Lumen", "Omni"
	site.Members[docAcc] = []string{"lumen"}
	var got string
	var sent map[string][]byte
	site.SkillWrite = func(method, skill string, files map[string][]byte) (string, string) {
		got, sent = method+" "+skill, files
		if skill == "lumen/deploy" {
			return "skill_in_repository", "It comes from the repository.\x1b[31m"
		}
		return "", ""
	}
	site.Skills = func(string, string, string, []string) map[string]any {
		return map[string]any{"result": map[string]any{"skills": []any{map[string]any{"company": "lumen", "uri": "skill://lumen/ops/SKILL.md",
			"frontmatter": map[string]any{"name": "ops", "description": "How to\n\x1b[31moperate"}}}}}
	}
	startDaemon(t, site)
	mm := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(args, &out)
		return out.String(), err
	}
	if _, err := mm("login", site.URL); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(t.TempDir(), "ops")
	write := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(folder, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("notes/a.md", "a")
	if _, err := mm("skills", "publish", folder); err == nil || !strings.Contains(err.Error(), "no SKILL.md") || got != "" {
		t.Fatalf("%v %q", err, got)
	}
	write("SKILL.md", "---\nname: ops\ndescription: x\n---\n")
	write(".git/config", "never sent")
	write("notes/.DS_Store", "never sent")
	write("private/key", "never sent")
	write("draft.md", "never sent")
	write(".skillignore", "# mine\nprivate/\ndraft.md\n")
	out, err := mm("skills", "publish", folder)
	if err != nil || got != "PUT lumen/ops" || !strings.Contains(out, "Published ops to lumen, files: 2") {
		t.Fatalf("%q %v %q", got, err, out)
	}
	if len(sent) != 2 || sent["SKILL.md"] == nil || string(sent["notes/a.md"]) != "a" {
		t.Fatalf("sent %v", sent)
	}
	if out, err = mm("skills"); err != nil || !strings.HasPrefix(out, "lumen  ops  How to") || strings.Contains(out, "\x1b") || strings.Count(out, "\n") != 1 {
		t.Fatalf("%q %v", out, err)
	}
	if out, err = mm("skills", "remove", "ops", "--company", "lumen"); err != nil || got != "DELETE lumen/ops" || sent != nil {
		t.Fatalf("%q %v %q", got, err, out)
	}
	if _, err = mm("skills", "remove", "deploy"); err == nil || err.Error() != "It comes from the repository.[31m" {
		t.Fatalf("%v", err)
	}
	if _, err = mm("skills", "remove", "ops", "--company", "omni"); err == nil || !strings.Contains(err.Error(), "not in a company") {
		t.Fatalf("%v", err)
	}
	site.Lock(func() { site.SkillWrite = nil })
	if _, err = mm("skills", "publish", folder); err == nil || !strings.Contains(err.Error(), "older than this mm") {
		t.Fatalf("%v", err)
	}
	if os.Symlink("SKILL.md", filepath.Join(folder, "link.md")) == nil { // Windows may not allow it
		if _, err = mm("skills", "publish", folder); err == nil || !strings.Contains(err.Error(), "link.md is a link") {
			t.Fatalf("%v", err)
		}
	}
}
