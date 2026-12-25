package engine

import (
	"encoding/json"
	"slices"
	"testing"
)

// The board event of a company reaches the local stream with its company,
// account, project and post; the features of a company say who has a board.
func TestBoardEventOnTheLocalStream(t *testing.T) {
	site := newSite(t)
	site.Members[accA] = []string{"lumen"}
	site.HelloFeatures = []string{CompanyBoardFeature}
	h := newHarness(t, site, accA)
	h.login()
	app := h.e.Bus.Subscribe()
	defer h.e.Bus.Unsubscribe(app)
	runDaemon(t, h)
	eventually(t, "SSE connected", func() bool { return h.e.Status().Streams["lumen"] == "sse" })
	for _, tc := range []struct{ data, project, id string }{
		{`{"kind":"board","id":"post00000000001","project":"site"}`, "site", "post00000000001"},
		{`{"kind":"board","id":"post00000000002","project":""}`, "", "post00000000002"},
		{`{"kind":"board","id":"site"}`, "site", ""}, // a server older than the board
		{`not json`, "", ""},
	} {
		site.Hint(accA, "lumen", "board", tc.data)
		var got map[string]string
		if err := json.Unmarshal(nextEvent(t, app, "board"), &got); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"company": "lumen", "account": accA, "project": tc.project, "id": tc.id}
		if len(got) != 4 || got["company"] != want["company"] || got["account"] != want["account"] || got["project"] != want["project"] || got["id"] != want["id"] {
			t.Fatalf("%s: %v", tc.data, got)
		}
	}
	if slices.Contains(h.e.Status().Features, "company_board_v1") {
		t.Fatal("mm offers the board to the Desktop: it is for agents")
	}
	eventually(t, "the company's features", func() bool {
		c := h.e.Companies()
		return len(c) == 1 && slices.Contains(c[0].Features, "company_board_v1")
	})
	// Who Desktop compares with by.id: the company's user of this device.
	if c := h.e.Companies(); c[0].User == "" {
		t.Fatal("no user in the company")
	}
}
