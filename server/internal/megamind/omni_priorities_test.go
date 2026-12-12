//go:build testing

package megamind

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOmniPriorityParser(t *testing.T) {
	tests := []struct {
		name, md, title            string
		done, total, percent, line int
		blocked                    string
		queue                      []string
	}{
		{name: "sem heading", md: "# Status\n- [ ] tarefa", percent: -1},
		{name: "um terço", md: "## Prioridade: Entregar escalas\n- [x] Um\n- [ ] Dois\n- [ ] Três", title: "Entregar escalas", done: 1, total: 3, percent: 33, line: 1},
		{name: "subseção e subtarefas", md: "## Prioridade: A\n### Etapa\n  + [X] Um\n    * [ ] Dois\n## Outra\n- [ ] Fora", title: "A", done: 1, total: 2, percent: 50, line: 1},
		{name: "fences", md: "```md\n## Prioridade: invisível\n```\n## Prioridade: A\n~~~\n- [ ] não conta\n~~~\n```\n- [ ] não conta\n```\n- [x] conta", title: "A", done: 1, total: 1, percent: 100, line: 4},
		{name: "bloqueio", md: "## Prioridade: A\n- [ ] Banco dos boletos (bloq. WGS)\n- [x] Feita (blocked Outro)", title: "A", done: 1, total: 2, percent: 50, line: 1, blocked: "WGS"},
		{name: "fila", md: "## Prioridade: A\n## Próximo: X\n- [x] feito\n## Next: Y\n- [ ] aberto", title: "A", percent: -1, line: 1, queue: []string{"X", "Y"}},
		{name: "concluída", md: "## Priority: A\n- [x] Um\n- [X] Dois", title: "A", done: 2, total: 2, percent: 100, line: 1},
		{name: "acentos", md: "## PRIORIDADE — **_`Ação`_**\n> atualizado: hoje\n## Prioridade: segunda", title: "Ação", percent: -1, line: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := omniParsePriorities(tt.md)
			if tt.title == "" {
				require.Nil(t, p.Title)
			} else {
				require.Equal(t, tt.title, *p.Title)
			}
			require.Equal(t, tt.done, p.Done)
			require.Equal(t, tt.total, p.Total)
			require.Equal(t, tt.line, p.Line)
			if tt.percent < 0 {
				require.Nil(t, p.Percent)
			} else {
				require.Equal(t, tt.percent, *p.Percent)
			}
			if tt.blocked != "" {
				require.Len(t, p.Blocked, 1)
				require.Equal(t, tt.blocked, p.Blocked[0].BlockedBy)
				require.Equal(t, 2, p.Blocked[0].Line)
			} else {
				require.Empty(t, p.Blocked)
			}
			require.Len(t, p.Queue, len(tt.queue))
			for i, title := range tt.queue {
				require.Equal(t, title, p.Queue[i].Title)
			}
			if tt.name == "fila" {
				require.Equal(t, 100, *p.Queue[0].Percent)
				require.Equal(t, 0, *p.Queue[1].Percent)
			}
			if tt.name == "acentos" {
				require.Equal(t, "hoje", *p.UpdatedAt)
			}
		})
	}
	p := omniParsePriorities("## Próxima prioridade: 1\n## Próximas: 2\n## Próximos: 3\n## Proxima: 4\n## Proximos: 5\n## Next: 6")
	require.Len(t, p.Queue, 5)
}
func TestOmniPriorityDiff(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := omniParsePriorities("## Prioridade: A\n- [ ] Banco (bloq. WGS)")
	events := omniDiffPriority(omniPriority{}, &p, now)
	require.Equal(t, []string{"started", "blocked"}, priorityKinds(events))
	same := omniParsePriorities("\n## Prioridade: A\n- [ ] Banco (bloq. WGS)")
	require.Empty(t, omniDiffPriority(p, &same, now.Add(time.Hour)))
	done := omniParsePriorities("## Prioridade: A\n- [x] Banco (bloq. WGS)")
	require.Equal(t, []string{"completed", "unblocked"}, priorityKinds(omniDiffPriority(same, &done, now.Add(time.Hour))))
	require.Empty(t, omniDiffPriority(done, &done, now.Add(2*time.Hour)))
	next := omniParsePriorities("## Prioridade: B")
	events = omniDiffPriority(done, &next, now.Add(3*time.Hour))
	require.Equal(t, []string{"changed"}, priorityKinds(events))
	require.Equal(t, "A", *events[0].PreviousTitle)
	require.Equal(t, 10800.0, events[0].DurationSeconds)
	require.Equal(t, now.Add(3*time.Hour).Format(time.RFC3339Nano), *next.StartedAt)
	removed := omniParsePriorities("")
	require.Equal(t, []string{"changed"}, priorityKinds(omniDiffPriority(next, &removed, now.Add(4*time.Hour))))
}
func priorityKinds(events []omniPriorityEvent) []string {
	out := []string{}
	for _, e := range events {
		out = append(out, e.Kind)
	}
	return out
}
