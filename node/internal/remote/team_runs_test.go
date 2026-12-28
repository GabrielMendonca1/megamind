package remote

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTeamRunNews(t *testing.T) {
	const correction = `{"rev":1,"news":[{"seq":1,"kind":"correction","by":"Ana","text":"new"}]}`
	const finding = `{"seq":2,"kind":"finding","by":"Ben","text":"info"}`
	for _, tc := range []struct {
		name, state, body string
		worker            bool
		want              int // -1 for a bad answer
	}{
		{"team", "working", "", false, 0},
		{"ended team", "ended", "", false, 0},
		{"no content", "working", "", true, 0},
		{"ended worker", "ended", "", true, 0},
		{"correction", "working", correction, true, 1},
		{"finding", "working", `{"rev":0,"news":[` + finding + `]}`, true, 1},
		{"missing correction", "working", `{"rev":1,"news":[]}`, true, -1},
		{"unknown kind", "working", strings.Replace(correction, "correction", "note", 1), true, -1},
		{"bad UTF-8", "working", strings.Replace(correction, `"new"`, "\"\xff\"", 1), true, -1},
		{"NUL", "working", strings.Replace(correction, `"new"`, `"a\u0000b"`, 1), true, -1},
		{"long", "working", strings.Replace(correction, `"new"`, `"`+strings.Repeat("x", 1<<16)+`"`, 1), true, -1},
		{"duplicate", "working", `{"rev":0,"news":[` + finding + `,` + finding + `]}`, true, -1},
		{"too many", "working", `{"rev":0,"news":[` + strings.Repeat(finding+`,`, 256) + finding + `]}`, true, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if seen, ok := body["seen"]; ok != tc.worker || ok && seen != float64(0) {
					t.Errorf("%v", body)
				}
				if tc.body == "" {
					w.WriteHeader(204)
					return
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			h := Hub{HTTP: srv.Client()}
			report := TeamRunReport{State: tc.state}
			if tc.worker {
				report.Seen = new(int)
			}
			out, err := h.TeamRun(t.Context(), Company{MCPURL: srv.URL}, "token", "run", report)
			if (err != nil) != (tc.want < 0) || err == nil && len(out.News) != tc.want {
				t.Fatalf("%+v, %v", out, err)
			}
		})
	}
}
