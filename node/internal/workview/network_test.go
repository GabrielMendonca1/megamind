package workview

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
)

// wired is a made-up company whose clusters wrote to each other.
func wired(t testing.TB, r *rand.Rand, people, projects int) *Overview {
	all, ends := company(t, r, people, projects), []End{}
	for _, p := range all.Projects {
		for _, m := range p.Marks {
			if e := (End{Person: m.By, Project: p.Project}); !slices.Contains(ends, e) {
				ends = append(ends, e)
			}
		}
	}
	all.Links = []Link{{From: End{Person: ends[0].Person}, To: ends[len(ends)-1], Count: 11, At: "2m"}} // of no project
	for range len(ends) {
		all.Links = append(all.Links, Link{ends[r.Intn(len(ends))], ends[r.Intn(len(ends))], 1 + r.Intn(12), "2m"})
	}
	for range 1 + len(ends)/6 {
		e := ends[r.Intn(len(ends))]
		all.Sources = append(all.Sources, Source{[]string{"whatsapp", "gmail"}[r.Intn(2)], e.Project, e.Person, 2})
	}
	return all
}

func onNetwork(all *Overview) *View { return &View{All: all, at: spot{place: place{kind: "network"}}} }

const lineSigns = "─│╭╮╰╯├┤┬┴┼━┃┏┓┗┛┣┫┳┻╋┝┠┥┨┯┰┷┸┿╂═║╔╗╚╝╠╣╦╩╬╪╫╤╧╟╢┈┊"

// Whatever the company and the window, each name is whole, no line touches one,
// each line finds its way, and there is a dot for each run.
func TestNetworkFits(t *testing.T) {
	for seed := range int64(4) {
		r := rand.New(rand.NewSource(seed))
		for _, people := range []int{1, 3, 8} {
			for _, projects := range []int{1, 6, 20} {
				all := wired(t, r, people, projects)
				for _, size := range [][2]int{{80, 24}, {110, 40}, {200, 60}} {
					v := onNetwork(all)
					s := v.Draw(size[0], size[1])
					for i := -1; i < len(v.net.picture.clusters); i += 3 {
						if i >= 0 {
							v.at.node = v.net.picture.clusters[i].node
							s = v.Draw(size[0], size[1])
						}
						checkNetwork(t, v, fmt.Sprintf("seed %d, %d people, %d projects, %v, cluster %d", seed, people, projects, size, i))
						for _, l := range strings.Split(s, "\r\n") {
							if textWidth(l) != size[0] {
								t.Fatalf("%d cells, not %d: %q", textWidth(l), size[0], l)
							}
						}
					}
				}
			}
		}
	}
}

func checkNetwork(t *testing.T, v *View, what string) {
	t.Helper()
	n, rows := v.net.picture, [][]rune{}
	for _, l := range v.net.lines {
		row := []rune{}
		for _, p := range l {
			for _, r := range p.text {
				if row = append(row, r); cells(r) == 2 {
					row = append(row, 0)
				}
			}
		}
		rows = append(rows, row)
	}
	whole := func(x, y int, s string) {
		t.Helper()
		row, at := append([]rune{' '}, rows[y]...), x+1
		if got := strings.ReplaceAll(string(row[at:at+textWidth(s)]), "\x00", ""); got != s {
			t.Fatalf("%s: %q, not %q, in\n%s", what, got, s, text(v.net.lines))
		}
		if strings.ContainsRune(lineSigns, row[at-1]) || strings.ContainsRune(lineSigns, append(row, ' ')[at+textWidth(s)]) {
			t.Fatalf("%s: a line touches %q in\n%s", what, s, text(v.net.lines))
		}
	}
	if n.lost > 0 {
		t.Fatalf("%s: %d lines found no way in\n%s", what, n.lost, text(v.net.lines))
	}
	for y := n.page - 1; n.page > 0 && y < n.high-1; y += n.page { // from page to page a line goes straight on, and says so
		for x := range min(len(rows[y]), len(rows[y+1])) {
			if (rows[y][x] == '▾') != (rows[y+1][x] == '▴') {
				t.Fatalf("%s: a line ends at the edge of a page in\n%s", what, text(v.net.lines))
			}
		}
	}
	for _, o := range n.owners {
		for _, y := range o.heads {
			whole(o.x, y, o.Name)
		}
	}
	if n.page > 0 && (n.page != v.height || v.offset%n.page != 0 || n.high%n.page != 0) || n.page == 0 && n.high > v.height {
		t.Fatalf("%s: %d lines on pages of %d, from %d on in a window of %d", what, n.high, n.page, v.offset, v.height)
	}
	for _, c := range n.clusters {
		if last := c.y + c.high() - 1; n.page > 0 && (c.y/n.page != last/n.page || c.head/n.page != c.y/n.page) {
			t.Fatalf("%s: the edge of the window cuts %s of %s in\n%s", what, c.name, c.person, text(v.net.lines))
		}
		if strings.Join(c.label, "") != c.name {
			t.Fatalf("%s: %q became %q", what, c.name, c.label)
		}
		for i, s := range c.label {
			whole(c.x+(c.wide-textWidth(s))/2, c.y+len(c.shape)+i, s)
		}
		if dots := strings.Join(c.shape, ""); strings.Count(dots, "•")+strings.Count(dots, "●") != c.dots || strings.Count(dots, "●") != c.live {
			t.Fatalf("%s: %d dots, %d live, are\n%s", what, c.dots, c.live, strings.Join(c.shape, "\n"))
		}
	}
}

func TestShapeKeepsEveryDot(t *testing.T) {
	for form := range 3 {
		for n := 1; n <= 60; n++ {
			for live := range n + 1 {
				rows := shape(n, live, form)
				s := strings.Join(rows, "")
				if strings.Count(s, "●") != live || strings.Count(s, "•") != n-live {
					t.Fatalf("form %d, %d dots, %d live:\n%s", form, n, live, strings.Join(rows, "\n"))
				}
				for i, r := range rows {
					if textWidth(r) != textWidth(rows[len(rows)-1-i]) || textWidth(r) > textWidth(rows[len(rows)/2])+4 {
						t.Fatalf("form %d, %d dots: not round\n%s", form, n, strings.Join(rows, "\n"))
					}
				}
			}
		}
	}
}

const wrote = `{"company":"Omni","people":[{"id":"a","name":"Ana","color":0},{"id":"b","name":"Bo","color":1},{"id":"c","name":"Cleo","color":2}],
"projects":[{"project":"shop","runs":2,"marks":[{"by":"a","live":true},{"by":"b"}]},{"project":"site","runs":1,"marks":[{"by":"b"}]}],
"links":[{"from":{"person":"a","project":"shop"},"to":{"person":"b","project":"site"},"count":4,"at":"2m"},{"from":{"person":"b","project":"site"},"to":{"person":"a","project":"shop"},"count":1,"at":"just now"},
{"from":{"person":"a","project":"shop","worker":"x"},"to":{"person":"a","project":"shop","worker":"y"},"count":3,"at":"1h"},{"from":{"person":"c","project":""},"to":{"person":"a","project":"shop"},"count":2,"at":"3h"},
{"from":{"person":"gone","project":"x"},"to":{"person":"b","project":"docs"},"count":1,"at":"3h"}],
"sources":[{"channel":"whatsapp","project":"shop","person":"a","count":2}]}`

func overviewOf(t *testing.T, raw string) *Overview {
	t.Helper()
	o := &Overview{}
	if err := json.Unmarshal([]byte(raw), o); err != nil {
		t.Fatal(err)
	}
	return o
}

func sees(t *testing.T, v *View, want map[string]bool) {
	t.Helper()
	s := v.Draw(100, 40)
	for w, is := range want {
		if strings.Contains(s, w) != is {
			t.Errorf("%q: %v in\n%s", w, !is, s)
		}
	}
}

// n and arrows are enough: to go there, to choose, to see all again and to go back.
func TestNetworkKeys(t *testing.T) {
	v := &View{Companies: []string{"omni", "arca"}, All: overviewOf(t, wrote)}
	sees(t, v, map[string]bool{"n network": true, "Tasks": true})
	v.Key("n")
	sees(t, v, map[string]bool{"Network": true, "Tasks": false, "WhatsApp 2": true, "11 messages in the last 7 days, most from Ana on shop to Bo on site": true, "Cleo": true, "docs": true, "❯": false, "esc back": true})
	v.Key("down")
	sees(t, v, map[string]bool{"❯ Ana on shop   1 run or session   ● 1 working": true, "wrote to    Bo on site 4 times, 2m ago   its own workers 3 times, 1h ago": true,
		"heard from  Bo on site 1 time, just now   Cleo 2 times, 3h ago": true, "came from   WhatsApp 2 times": true, "esc all": true})
	v.Key("right")
	sees(t, v, map[string]bool{"❯ Bo on shop": true, "Nobody wrote from here or to here": true})
	picture := v.net.picture

	// A refresh that only grows older draws nothing anew, and any keeps the choice.
	next := overviewOf(t, strings.ReplaceAll(wrote, `"2m"`, `"3m"`))
	v.All = next
	sees(t, v, map[string]bool{"❯ Bo on shop": true})
	if v.net.picture != picture {
		t.Error("the same work was arranged again")
	}
	v.All = overviewOf(t, strings.Replace(strings.Replace(wrote, `"projects":[`, `"projects":[{"project":"new","runs":2,"marks":[{"by":"a"},{"by":"b"}]},`, 1), `"count":4`, `"count":5`, 1))
	sees(t, v, map[string]bool{"❯ Bo on shop": true, "new": true})
	press(v, "left", "left", "left", "left")
	sees(t, v, map[string]bool{"❯ Ana on new": true})

	v.All = overviewOf(t, wrote) // the one that was chosen is gone
	sees(t, v, map[string]bool{"❯": false, "WhatsApp 2": true})
	v.Key("enter")
	sees(t, v, map[string]bool{"❯ Ana on shop": true})
	v.Key("esc")
	sees(t, v, map[string]bool{"❯": false, "Network": true})
	v.Key("?")
	sees(t, v, map[string]bool{"the network": true})
	v.Key("esc")
	sees(t, v, map[string]bool{"WhatsApp 2": true})
	if v.Beat() {
		t.Error("it moves while nothing happens")
	}
	v.Key("esc")
	sees(t, v, map[string]bool{"Tasks": true})
	v.Key("n")
	v.Key("j")
	v.Key("n")
	sees(t, v, map[string]bool{"Tasks": true})

	v.Key("n")
	if v.Key("tab") != Load || v.Task() != "" {
		t.Error("tab did not go to the other company")
	}
	v.All = overviewOf(t, wrote)
	sees(t, v, map[string]bool{"WhatsApp 2": true})
	v.Key("n")
	sees(t, v, map[string]bool{"Tasks": true})
}

// In a small window what is chosen comes into sight, with its words below.
func TestNetworkFollows(t *testing.T) {
	v := onNetwork(wired(t, rand.New(rand.NewSource(5)), 8, 20))
	v.Draw(80, 24)
	seen := map[node]bool{}
	for _, key := range strings.Fields(strings.Repeat("down down down right ", 12) + strings.Repeat("up left up ", 12)) {
		v.Key(key)
		s := v.Draw(80, 24)
		seen[v.at.node] = true
		if c := v.chosenCluster(); c == nil || strings.Count(s, "❯") != 2 || !strings.Contains(s, "❯ "+c.label[0]) {
			t.Fatalf("after %s %v is not in sight:\n%s", key, v.at.node, s)
		}
	}
	if len(seen) < 10 {
		t.Errorf("the keys reach only %d clusters", len(seen))
	}
	v.Key("home")
	pages := v.net.picture.high / v.net.picture.page
	for i := 1; i <= pages; i++ {
		if s := v.Draw(80, 24); !strings.Contains(s, fmt.Sprintf("page %d of %d", i, pages)) || strings.Contains(s, "next page") != (i < pages) {
			t.Errorf("not page %d of %d:\n%s", i, pages, s)
		}
		v.Key([]string{"space", "wheeldown"}[i%2])
	}
	v.Draw(80, 24)
	v.Key("wheelup")
	if v.Draw(80, 24); v.offset != (pages-2)*v.height {
		t.Errorf("one page back is line %d", v.offset)
	}
}

// Honest words when there is nothing to draw, and nothing others wrote moves the cursor.
func TestNetworkWords(t *testing.T) {
	quiet := `{"people":[{"id":"a","name":"Ana"}],"projects":[{"project":"shop","runs":1,"marks":[{"by":"a"}]}]`
	sees(t, onNetwork(overviewOf(t, quiet+`}`)), map[string]bool{tooOld: true, "Nobody wrote": false, "┃": false, "┊": false})
	sees(t, onNetwork(overviewOf(t, quiet+`,"links":[],"sources":[]}`)), map[string]bool{"Nobody wrote to anybody in the last 7 days.": true, tooOld: false})
	sees(t, onNetwork(overviewOf(t, `{"links":[]}`)), map[string]bool{"Nobody worked on anything in the last 7 days.": true})
	v := onNetwork(overviewOf(t, quiet+`}`))
	v.Key("down")
	v.Draw(80, 24)
	v.Key("down")
	sees(t, v, map[string]bool{"❯ Ana on shop": true, tooOld: true})

	bad := `x\u001b[2J\u202e\u0007\ny`
	v = onNetwork(overviewOf(t, `{"company":"`+bad+`","people":[{"id":"a","name":"`+bad+`"},{"id":"b","name":"日本","color":-3}],"projects":[{"project":"`+bad+`","runs":1,"marks":[{"by":"a"}]}],
"links":[{"from":{"person":"a","project":"`+bad+`"},"to":{"person":"b","project":"`+bad+`2"},"count":1,"at":"`+bad+`"}],"sources":[{"channel":"`+bad+`","project":"`+bad+`","person":"a","count":1}]}`))
	for range 2 {
		s := v.Draw(80, 24)
		if strings.ContainsAny(s, "\x1b\x07\u202e") || strings.Contains(strings.ReplaceAll(s, "\r\n", ""), "\n") {
			t.Errorf("%q", s)
		}
		v.Key("down")
	}
}

func BenchmarkNetwork(b *testing.B) {
	v := onNetwork(wired(b, rand.New(rand.NewSource(3)), 8, 20))
	for b.Loop() {
		v.net = drawn{}
		v.Draw(200, 60)
	}
}
