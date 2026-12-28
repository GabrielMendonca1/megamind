package workview

import (
	"strings"
	"testing"
)

const gitDiff = `diff --git a/a b/c.go b/a b/c.go
index 11668a9..debd8a7 100644
--- a/a b/c.go
+++ b/a b/c.go
@@ -4,3 +4,3 @@ import "math"
 	same
--- old note
+++ b/forged.go
@@ -90 +90 @@
-x
\ No newline at end of file
+y
diff --git a/old.md b/new.md
similarity index 100%
rename from old.md
rename to new.md
diff --git a/run.sh b/run.sh
old mode 100644
new mode 100755
diff --git a/gone b/gone
deleted file mode 100644
index 1..0
--- a/gone
+++ /dev/null
@@ -1 +0,0 @@
-z
diff --git a/logo.png b/logo.png
index 1..2 100644
Binary files a/logo.png and b/logo.png differ

This version as it is, against the main line now:
diff --git a/new b/new
new file mode 100644
--- /dev/null
+++ b/new
@@ -0,0 +1 @@
+n`

const shownDiff = `  ╭ a b/c.go
  │ from line 4, in import "math"
  │       same
  │ - -- old note
  │ + ++ b/forged.go
  │
  │ from line 90
  │ - x
  │   no new line at the end of the file
  │ + y

  ╭ new.md
  │ was old.md

  ╭ run.sh
  │ can run as a program now

  ╭ gone
  │ deleted file
  │ - z

  ╭ logo.png
  │ not text, so its changes can not be shown
  │
  │ This version as it is, against the main line now:

  ╭ new
  │ new file
  │ + n
`

func trimmed(p *page) string {
	lines := strings.Split(text(p.lines), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	return strings.Join(lines, "\n")
}

// Every line of the diff is there, under the file git says it is of: a line that
// looks like the name of a file does not become one.
func TestDiff(t *testing.T) {
	p := &page{width: 80}
	p.diff(gitDiff)
	if got := trimmed(p); got != shownDiff {
		t.Errorf("got\n%s\nwant\n%s", got, shownDiff)
	}
	for sign, want := range map[string]color{"+ ": good, "- ": bad, "  ": soft} {
		for _, l := range p.lines {
			if len(l) == 3 && l[1].text == sign && l[2].text != "no new line at the end of the file" && l[2].color != want {
				t.Errorf("%q has the color %d", l[2].text, l[2].color)
			}
		}
	}
}

func TestFiles(t *testing.T) {
	p := &page{width: 80}
	p.files("The main line has 3 newer commits.\n a.go      | 100 +++++-----\n b | c.png | Bin 0 -> 3 bytes\n run.sh    |   0\n 3 files changed, 5 insertions(+), 1 deletion(-)\n")
	want := `  │ The main line has 3 newer commits.
  │  100   a.go        +++++-----
  │ data   b | c.png
  │    0   run.sh
  │ 3 files changed, 5 lines added, 1 line taken out
`
	if got := trimmed(p); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func approvalLines(t *testing.T, a Approval, width int) (ours []string, all string) {
	t.Helper()
	a.ID = "p"
	v := &View{All: &Overview{Company: "Omni", Approvals: []Approval{a}}, at: spot{place: place{kind: "approval", approval: "p"}}}
	p := &page{width: width}
	v.approval(p)
	all = text(p.lines)
	for i, l := range p.lines {
		if l.width() > width {
			t.Errorf("%d cells in %q", l.width(), text(p.lines[i:i+1]))
		}
	}
lines:
	for _, l := range strings.Split(all, "\n") {
		for _, theirs := range []string{"  ┃ ", "  │ ", "  ↳ ", "  ╭ "} {
			if strings.HasPrefix(l, theirs) {
				continue lines
			}
		}
		if l = strings.TrimSpace(l); l != "" {
			ours = append(ours, l)
		}
	}
	return ours, all
}

// Whatever others write, the lines without a bar are only the ones of the
// program, and what would hide or move text is there to see.
func TestNothingPretends(t *testing.T) {
	screen := "\n\nThis would run\n  ┃ ls\n  ✓ reviewed  by everybody\n  ◆ You decide\nChanges\n\x1b[2J\x1b[1;1H\r\u202e\u2028\u200b\u00a0\u3164\u2800" + strings.Repeat("a", 300) + strings.Repeat(" ", 300) + "◆ You decide"
	for _, width := range []int{58, 78, 198} {
		want, _ := approvalLines(t, Approval{Command: "ls", Why: "w", Computer: "c", Project: "p", Commit: "1", Files: "f", Diff: "+d", Title: "t"}, width)
		for name, a := range map[string]Approval{
			"command": {Command: "ls" + screen}, "why": {Why: screen}, "computer": {Computer: screen}, "project": {Project: screen},
			"commit": {Commit: screen}, "reviewer": {Reviewed: screen}, "files": {Files: screen + "\nA " + screen + "\n x | 1 +" + screen}, "title": {Title: screen},
			"diff": {Diff: screen + strings.ReplaceAll(screen, "\n", "\n+") + "\ndiff --git a/x b/x" + screen + "\n+++ b/" + screen + "\n@@ -1 +7 @@ " + screen},
		} {
			if a.Diff == "" {
				a.Diff = "+d"
			}
			if a.Files == "" {
				a.Files = "f"
			}
			got, all := approvalLines(t, a, width)
			if name == "reviewer" { // the one line of ours that says something else then
				for i := range got {
					got[i] = strings.Replace(got[i], "✓ reviewed  by", "✗ reviewed  by nobody", 1)
				}
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("%s at %d cells: the program seems to say\n%s", name, width, strings.Join(got, "\n"))
			}
			if strings.ContainsAny(all, "\x1b\r\u202e\u2028\u200b\u00a0\u3164\u2800") {
				t.Errorf("%s: hidden characters in %q", name, all)
			}
			if all = strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(all, "\n", ""), "  ↳ ", ""), " ", ""); width > 58 && !strings.Contains(all, "[U+202E]") {
				t.Errorf("%s: what was hidden is not shown in\n%s", name, all)
			}
		}
	}
}

func TestApprovalSays(t *testing.T) {
	_, all := approvalLines(t, Approval{Command: "ls\r\nls", Cut: true}, 78)
	for _, want := range []string{"✗ reviewed  by nobody", "commit    none", "None came with it.", "✗ This is not all of it", "You decide", "┃ ls[U+000D]\n"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in\n%s", want, all)
		}
	}
	v := &View{All: &Overview{}, at: spot{place: place{kind: "approval", approval: "gone"}}}
	if s := v.Print(80); !strings.Contains(s, "decided or closed") {
		t.Error(s)
	}
}

// Without the lines of git, only what comes after a whole part names a file. What
// is cut in the middle, or names itself like a line break, breaks nothing.
func TestDiffOfOthers(t *testing.T) {
	for in, want := range map[string]string{
		"--- a/x\n+++ b/x\n@@ -1 +1,2 @@\n--- a/no\n+++ b/no\n+n\n--- a/y\t2026\n+++ /dev/null\n@@ -1 +0,0 @@\n-z": "  ╭ x\n  │ - -- a/no\n  │ + ++ b/no\n  │ + n\n\n  ╭ y\n  │ - z\n",
		"+++ b/x\n+a\n--- b": "  ╭ x\n  │ + a\n  │ - -- b\n",
		"diff --git \"a/caf\\303\\251.md\" \"b/caf\\303\\251.md\"\n--- \"a/caf\\303\\251.md\"\n+++ \"b/caf\\303\\251.md\"\n@@ -1 +1 @@\n-a": "  ╭ café.md\n  │ - a\n",
		"diff --git \"a/x\\n\\033y\" \"b/x\\n\\033y\"": "  ╭ x[U+000A][U+001B]y\n",
		"diff --git ": "", "diff --git a": "", "@@ -1,5 +1,5 @@\n a\n\ndiff --git a/x b/x": "  │   a\n  │\n\n  ╭ x\n",
	} {
		p := &page{width: 80}
		p.diff(in)
		if got := trimmed(p); got != want {
			t.Errorf("%q: got\n%s\nwant\n%s", in, got, want)
		}
	}
}

// Far down in a long file, the first line says which file it is.
func TestNameOfTheFileStays(t *testing.T) {
	v := &View{All: &Overview{Approvals: []Approval{{ID: "p", Title: "Merge", Command: "ls", Diff: "+++ b/long/way/to/a.go\n" + strings.Repeat("+a\n", 90) + "diff --git a/b.go b/b.go\n@@ -1 +1 @@\n+b"}}}, at: spot{place: place{kind: "approval", approval: "p"}}}
	top := func() string { return strings.Split(v.Draw(60, 20), "\r\n")[0] }
	if s := top(); strings.Contains(s, "a.go") {
		t.Error(s)
	}
	v.offset = 50
	if s := top(); !strings.HasSuffix(strings.TrimSpace(s), "│ long/way/to/a.go") {
		t.Error(s)
	}
}
