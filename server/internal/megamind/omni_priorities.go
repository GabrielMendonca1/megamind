package megamind

import (
	"math"
	"regexp"
	"strings"
)

type omniPriorityBlocked struct {
	Text      string `json:"text"`
	BlockedBy string `json:"blockedBy"`
	Line      int    `json:"line"`
}
type omniPriorityQueue struct {
	Title   string `json:"title"`
	Percent *int   `json:"percent"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
}
type omniPriority struct {
	Title     *string               `json:"title"`
	Percent   *int                  `json:"percent"`
	Done      int                   `json:"done"`
	Total     int                   `json:"total"`
	Blocked   []omniPriorityBlocked `json:"blocked"`
	Queue     []omniPriorityQueue   `json:"queue"`
	Line      int                   `json:"line"`
	UpdatedAt *string               `json:"updated_at"`
	StartedAt *string               `json:"started_at"`
}

var (
	omniPriorityHeading = regexp.MustCompile(`(?i)^(#{1,6})\s+(prioridade atual|prioridade|priority)\s*[:\-—–]\s*(.+?)\s*$`)
	omniQueueHeading    = regexp.MustCompile(`(?i)^(#{1,6})\s+(próxima prioridade|próximas?|próximos?|proxim[ao]s?|next)\s*[:\-—–]\s*(.+?)\s*$`)
	omniAnyHeading      = regexp.MustCompile(`^(#{1,6})\s+`)
	omniCheckbox        = regexp.MustCompile(`^\s*[-*+]\s+\[( |x|X)\]\s+(.+)$`)
	omniBlocked         = regexp.MustCompile(`(?i)\((bloq\.?|bloqueado|bloqueada|blocked)\b([^)]*)\)`)
	omniUpdated         = regexp.MustCompile(`(?i)^>\s*atualizado:\s*(.*?)\s*$`)
)

var priorityMarkup = strings.NewReplacer("**", "", "_", "", "`", "")

func omniPriorityTitle(s string) string {
	return strings.TrimSpace(priorityMarkup.Replace(s))
}

// Parse only visible lines, retaining their original 1-based positions. A fence
// closes only with the same marker and at least the opening marker's length.
func omniParsePriorities(md string) omniPriority {
	p := omniPriority{Blocked: []omniPriorityBlocked{}, Queue: []omniPriorityQueue{}}
	if md == "" {
		return p
	}
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var fence byte
	fenceLen := 0
	for i, line := range lines {
		s := strings.TrimSpace(line)
		n := 0
		if len(s) > 0 && (s[0] == '`' || s[0] == '~') {
			for n < len(s) && s[n] == s[0] {
				n++
			}
		}
		if fence != 0 {
			if n >= fenceLen && s[0] == fence && strings.TrimSpace(s[n:]) == "" {
				fence = 0
			}
			lines[i] = ""
		} else if n >= 3 {
			fence = s[0]
			fenceLen = n
			lines[i] = ""
		}
	}
	section := func(start, level int) (int, int, []omniPriorityBlocked) {
		done, total := 0, 0
		blocked := []omniPriorityBlocked{}
		for i := start + 1; i < len(lines); i++ {
			if h := omniAnyHeading.FindStringSubmatch(lines[i]); h != nil && len(h[1]) <= level {
				break
			}
			task := omniCheckbox.FindStringSubmatch(lines[i])
			if task == nil {
				continue
			}
			total++
			if task[1] != " " {
				done++
				continue
			}
			if b := omniBlocked.FindStringSubmatch(task[2]); b != nil {
				by := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(b[2]), "."))
				blocked = append(blocked, omniPriorityBlocked{task[2], by, i + 1})
			}
		}
		return done, total, blocked
	}
	for i, line := range lines {
		if strings.HasPrefix(line, ">") && p.UpdatedAt == nil {
			if m := omniUpdated.FindStringSubmatch(line); m != nil {
				p.UpdatedAt = new(m[1])
			}
		}
		if !strings.HasPrefix(line, "#") {
			continue
		}
		if m := omniPriorityHeading.FindStringSubmatch(line); m != nil && p.Title == nil {
			p.Title = new(omniPriorityTitle(m[3]))
			p.Line = i + 1
			p.Done, p.Total, p.Blocked = section(i, len(m[1]))
			p.Percent = omniPriorityPercent(p.Done, p.Total)
		}
		if m := omniQueueHeading.FindStringSubmatch(line); m != nil && len(p.Queue) < 5 {
			done, total, _ := section(i, len(m[1]))
			p.Queue = append(p.Queue, omniPriorityQueue{omniPriorityTitle(m[3]), omniPriorityPercent(done, total), done, total})
		}
	}
	return p
}
func omniPriorityPercent(done, total int) *int {
	if total == 0 {
		return nil
	}
	return new(int(math.Round(100 * float64(done) / float64(total))))
}
