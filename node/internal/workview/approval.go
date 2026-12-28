package workview

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

func (v *View) approval(p *page) string {
	at := slices.IndexFunc(v.All.Approvals, func(a Approval) bool { return a.ID == v.at.approval })
	if at < 0 {
		p.prose(ink, "Nothing to decide here any more: it was decided or closed.")
		return "Waits for you"
	}
	a := v.All.Approvals[at]
	if textWidth(v.All.Company+" › "+a.Title) > p.width { // the line above cuts it
		p.quote(ink, a.Title, bar, piece{})
		p.add()
	}
	p.add(strong(say(ink, "This would run")))
	p.quote(code, a.Command, say(you, "  ┃ "), piece{})
	p.add()
	fact := func(mark piece, what, value string) { p.quote(ink, value, mark, say(soft, "%-10s", what)) }
	fact(bar, "on", cmp.Or(a.Computer, "a computer without a name")+", in "+cmp.Or(a.Project, "no project"))
	fact(bar, "commit", cmp.Or(a.Commit, "none"))
	if a.Reviewed == "" {
		fact(say(bad, "  ✗ "), "reviewed", "by nobody")
	} else {
		fact(say(good, "  ✓ "), "reviewed", "by "+a.Reviewed)
	}
	fact(bar, "why", cmp.Or(strings.ReplaceAll(a.Why, "\r\n", "\n"), "not said"))
	p.add()
	p.add(strong(say(you, "  ◆ You decide")), say(soft, ", in the browser. Nothing runs before that.")) // the place for a key
	if a.Files != "" {
		p.heading("Files")
		p.files(a.Files)
	}
	p.heading("Changes")
	if a.Diff != "" {
		p.diff(strings.ReplaceAll(a.Diff, "\r\n", "\n")) // files of Windows
	} else {
		p.prose(soft, "  None came with it.")
	}
	if a.Cut {
		p.add()
		p.prose(bad, "✗ This is not all of it: the changes were too long to send.")
	}
	return unmask(a.Title)
}

var bar = say(rule, "  │ ")

// quote shows the words of others whole and behind a bar, or a ↳ where a line of
// theirs goes on. At the left of it only the program writes, so no text can pass
// for a part of the screen.
func (p *page) quote(c color, s string, mark, label piece) {
	next := say(ink, "%s", strings.Repeat(" ", textWidth(label.text)))
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		first := mark
		for _, row := range wrap(unmask(l), p.width-4-textWidth(label.text)) {
			p.add(first, label, say(c, "%s", row))
			first, label = say(rule, "  ↳ "), next
		}
		if next.text != "" {
			mark = bar
		}
	}
}

// unmask shows what clean would take out, and what looks like something else:
// who approves has to see it. Two marks on one letter are writing, more are not.
func unmask(s string) string {
	var b strings.Builder
	marks := 0
	for _, r := range s {
		if marks++; !unicode.Is(unicode.M, r) {
			marks = 0
		}
		switch {
		case r == '\t':
			b.WriteString("    ")
		case marks > 2, !unicode.IsPrint(r), r == 0x2800, unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector):
			fmt.Fprintf(&b, "[%U]", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

var (
	fileStat = regexp.MustCompile(`^ (.*\S) +\| +(\d+|Bin)(?: ([+-]*)$| .*|$)`)
	fileMark = map[string]string{"A": "added", "M": "changed", "D": "deleted", "R": "renamed"}
	gitWords = strings.NewReplacer(" insertions(+)", " lines added", " insertion(+)", " line added", " deletions(-)", " lines taken out", " deletion(-)", " line taken out",
		"new mode 100755", "can run as a program now", "new mode 100644", "can not run as a program any more", "file mode 100644", "file", "file mode 100755", "file that can run", "file mode 120000", "link")
	hunk = regexp.MustCompile(`^@@ -\d+(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(.*)`)
)

// spelled is a name as people write it: git writes é as "\303\251".
func spelled(name string) string {
	if s, err := strconv.Unquote(name); err == nil && name[0] == '"' {
		name = strings.ToValidUTF8(s, "?")
	}
	return unmask(name)
}

// files is what git diff --stat says: how many lines change in which file.
func (p *page) files(s string) {
	lines, most := strings.Split(strings.Trim(s, "\n"), "\n"), 0
	for _, l := range lines {
		if m := fileStat.FindStringSubmatch(l); m != nil {
			most = max(most, textWidth(spelled(m[1])))
		}
	}
	for _, l := range lines {
		letter, name, _ := strings.Cut(l, " ")
		if m := fileStat.FindStringSubmatch(l); m != nil {
			p.quote(code, spelled(m[1]), bar, say(ink, "%4s   ", strings.Replace(m[2], "Bin", "data", 1)))
			if room, all := min(24, p.width-most-14), len(m[3]); room > 4 && all > 0 {
				size := func(sign string) string {
					return strings.Repeat(sign, (strings.Count(m[3], sign)*min(room, all)+all-1)/all)
				}
				last := &p.lines[len(p.lines)-1]
				*last = append(*last, say(good, "%s%s", strings.Repeat(" ", most+14-last.width()), size("+")), say(bad, "%s", size("-")))
			}
		} else if fileMark[letter] != "" {
			p.quote(code, name, bar, say(soft, "%-10s", fileMark[letter]))
		} else if strings.HasPrefix(l, " ") {
			p.quote(soft, gitWords.Replace(l[1:]), bar, piece{})
		} else {
			p.quote(ink, l, bar, piece{})
		}
	}
}

// diff counts the lines of each part, as git gives them, so that a line of a file
// that looks like the name of the next one stays a line.
func (p *page) diff(s string) {
	title, was, old, added, start := "", "", 0, 0, len(p.lines)
	name := func(s string) {
		if s = strings.TrimSpace(s); s == title {
			return
		} else if len(p.lines) > start {
			p.add()
		}
		title, p.parts = s, append(p.parts, part{len(p.lines), s})
		p.quote(code, s, say(rule, "  ╭ "), piece{})
		p.lines[len(p.lines)-1][2].bold = true
	}
	count := func(s string) int { n, _ := strconv.Atoi(cmp.Or(s, "1")); return n }
	path := func(s, side string) string {
		s, _, _ = strings.Cut(s, "\t")
		return strings.TrimPrefix(spelled(s), side)
	}
	for l := range strings.SplitSeq(strings.Trim(s, "\n"), "\n") {
		sign, m := l[:min(1, len(l))], hunk.FindStringSubmatch(l)
		top := old == 0 && added == 0 // git says what file it is, or what the next part is
		is := func(start string) bool { return top && strings.HasPrefix(l, start) }
		switch {
		case strings.HasPrefix(l, "diff --git "): // no line of a file starts like this: theirs have a sign
			title, old, added = "", 0, 0
			if half := 11 + (len(l)-11)/2; path(l[11:half], "a/") == path(l[min(half+1, len(l)):], "b/") {
				name(path(l[11:half], "a/"))
			}
		case m != nil:
			old, added = count(m[1]), count(m[3])
			if m[2] > "1" { // else it is the start of the file
				if len(p.lines) > start && p.lines[len(p.lines)-1][0] == bar {
					p.add(bar)
				}
				p.quote(soft, "from line "+m[2]+strings.Replace(m[4], " ", ", in ", 1), bar, piece{})
			}
		case is("rename from "), is("--- "):
			if was = l[4:]; sign == "r" {
				was = l[12:]
			}
		case is("rename to "):
			name(spelled(l[10:]))
			p.quote(soft, "was "+spelled(was), bar, piece{})
		case is("+++ /dev/null"):
			name(path(was, "a/"))
		case is("+++ "):
			name(path(l[4:], "b/"))
		case is("index "), is("similarity "), is("old mode "):
		case is("Binary files "):
			p.quote(soft, "not text, so its changes can not be shown", bar, piece{})
		case sign == "+":
			added--
			p.quote(good, l[1:], bar, say(good, "+ "))
		case sign == "-":
			old--
			p.quote(bad, l[1:], bar, say(bad, "- "))
		case sign == " ", l == "" && !top:
			old, added = old-1, added-1
			p.quote(soft, strings.TrimPrefix(l, " "), bar, say(soft, "  "))
		case sign == "\\":
			p.quote(soft, "no new line at the end of the file", bar, say(ink, "  "))
		default:
			old, added = 0, 0
			p.quote(ink, gitWords.Replace(l), bar, piece{})
		}
	}
}
