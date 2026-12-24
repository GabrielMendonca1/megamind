package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// boardServer is mm with a session of company (or of none) and the given
// companies connected. It records the companies a call reached.
func boardServer(t *testing.T, company string, companies []string, answer func(CallParams) Reply) (*fixture, *[]string) {
	t.Helper()
	reached := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/sessions/" + mine:
			fmt.Fprintf(w, `{"session_id":%q,"company":%q}`, mine, company)
		case "GET /v1/local/sessions":
			// A session of this computer that took the name of the address.
			io.WriteString(w, `{"items":[{"session_id":"`+ownID+`","label":"board"}]}`)
		default:
			t.Errorf("the board reached the local API: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &fixture{s: &Server{Local: Endpoint{URL: srv.URL, Token: "api"}, Companies: func() []string { return companies },
		Hub: func(_ context.Context, slug, method string, params any) (Reply, error) {
			if method == "tools/list" {
				return success(object{"tools": CompanyTools()}), nil
			}
			p := params.(CallParams)
			if p.Arguments["company"] != nil {
				t.Errorf("company went to the hub: %v", p.Arguments)
			}
			*reached = append(*reached, slug)
			return answer(p), nil
		}}}, reached
}

func boardOK(CallParams) Reply { return toolResult(`{"id":"post00000000001"}`) }

// The board is the session's company's; a session of none names it, also
// when only one is connected, and gets the candidates otherwise.
func TestBoardCompany(t *testing.T) {
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"send_message", map[string]any{"to": "board", "body": "x"}},
		{"send_message", map[string]any{"to": " Board ", "body": "x", "ask": true}},
		{"delegate_task", map[string]any{"to": "board", "title": "t", "body": "x"}},
		{"read_board", map[string]any{}},
	}
	for _, tc := range []struct {
		name, company, pass string
		companies           []string
		want                string // the company reached, or the error
	}{
		{"its own", "blue", "", []string{"blue", "red"}, "blue"},
		{"its own, the only one", "blue", "", []string{"blue"}, "blue"},
		{"another, named", "blue", "red", []string{"blue", "red"}, "red"},
		{"none", "", "", []string{"blue", "red"}, "ambiguous_company"},
		{"none, one connected", "", "", []string{"blue"}, "ambiguous_company"},
		{"none, named", "", "red", []string{"blue", "red"}, "red"},
		{"none, one connected and named", "", "blue", []string{"blue"}, "blue"},
		{"none, one connected, another named", "", "red", []string{"blue"}, "unknown_company"},
		{"its own is not connected", "green", "", []string{"blue", "red"}, "ambiguous_company"},
	} {
		for _, call := range calls {
			f, reached := boardServer(t, tc.company, tc.companies, boardOK)
			args := map[string]any{}
			for k, v := range call.args {
				args[k] = v
			}
			if tc.pass != "" {
				args["company"] = tc.pass
			}
			text, isError := f.call(t, caller{session: mine}, call.tool, args)
			if !isError {
				if !slices.Equal(*reached, []string{tc.want}) {
					t.Errorf("%s, %s: reached %v, want %s", tc.name, call.tool, *reached, tc.want)
				}
				continue
			}
			var e struct {
				Error struct {
					Code       string
					Candidates []string
				}
			}
			_ = json.Unmarshal([]byte(text), &e)
			if e.Error.Code != tc.want || !slices.Equal(e.Error.Candidates, tc.companies) || len(*reached) != 0 {
				t.Errorf("%s, %s: %s (reached %v), want %s", tc.name, call.tool, text, *reached, tc.want)
			}
		}
	}
	// With no company there is no board.
	f, _ := boardServer(t, "", nil, boardOK)
	if text, isError := f.call(t, caller{session: mine}, "send_message", map[string]any{"to": "board", "body": "x"}); !isError || !strings.Contains(text, "no_company") {
		t.Errorf("without a company: %s", text)
	}
}

// Against a server older than the board the answer says what is missing;
// other misses pass as they are.
func TestBoardOldServer(t *testing.T) {
	miss := func(field string) func(CallParams) Reply {
		return func(CallParams) Reply {
			return toolError("not_found", "No session matches this address.", object{"field": field})
		}
	}
	for field, want := range map[string]string{"to": "unsupported_feature", "project": "not_found", "reply_to": "not_found"} {
		f, _ := boardServer(t, "blue", []string{"blue"}, miss(field))
		text, isError := f.call(t, caller{session: mine}, "send_message", map[string]any{"to": "board", "body": "x"})
		if !isError || !strings.Contains(text, `"`+want+`"`) {
			t.Errorf("%s: %s", field, text)
		}
	}
}
