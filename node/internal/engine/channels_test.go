package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"megamind/node/internal/channels"
	"megamind/node/internal/mcp"
)

func TestChannelProjectHasOneServerAndPerson(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	h, a, b := twoServers(t)
	for _, slug := range []string{"lumen", "omni"} {
		_, err := h.e.MapProject(accA, slug, "tools", t.TempDir())
		must(t, err)
	}
	c, err := LocalChannels(h.e.opt.Layout)
	must(t, err)
	if c.Account != accA || len(c.Projects) != 2 ||
		!slices.Contains(c.Projects, channels.Project{Server: a.URL, Person: accA, Company: "lumen", Key: "tools"}) ||
		!slices.Contains(c.Projects, channels.Project{Server: b.URL, Person: accB, Company: "omni", Key: "tools"}) {
		t.Fatal(c)
	}
}

func TestChannelReaderFollowsSessionAndMap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	h, _, b := twoServers(t)
	cwd := h.mapped(t, accA, "omni", "tools", t.TempDir())
	in := SessionOpen{ID: "01000000-0000-4000-8000-000000000001", Harness: "pi", Cwd: cwd, PID: 2147483600}
	h.open(t, in)
	r := h.e.channelSession(t.Context(), in.ID)
	want := channels.Project{Server: b.URL, Person: accB, Company: "omni", Key: "tools"}
	if r == nil || r.Client.Account != accA || r.Project != want || !r.Live() {
		t.Fatal("reader is not the person at the server of this project")
	}
	for _, child := range []SessionOpen{
		{ID: "01000000-0000-4000-8000-000000000002", Harness: "pi", PID: in.PID + 1, Cwd: cwd, Command: "hub-open"},
		{ID: "01000000-0000-4000-8000-000000000003", Harness: "pi", PID: in.PID + 2, Cwd: cwd, Origin: in.ID},
	} {
		h.open(t, child)
		if h.e.channelSession(t.Context(), child.ID) != nil {
			t.Error("a delegated session inherited the person's channels")
		}
	}
	h.mapped(t, accA, "omni", "tools", t.TempDir())
	if r.Live() || h.e.channelSession(t.Context(), in.ID) != nil {
		t.Fatal("reader followed a remap")
	}
	h.mapped(t, accA, "omni", "tools", cwd)
	must(t, h.e.CloseSession(t.Context(), in.ID))
	h.open(t, in)
	if r.Live() || h.e.channelSession(t.Context(), in.ID) == nil {
		t.Fatal("reader survived reusing a session id")
	}
}

// Publishing an answer is not consent to send the conversation to a hub.
// Clients can repeat an outside message without its quote marks, and can
// publish that snapshot again on a reload, even after a grant has gone.
func TestChannelQuotesStayOffTheHub(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	hub, h := signedIn(t, "lumen")
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	in := SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: cwd, PID: 2147483600}
	h.open(t, in)
	ctx := t.Context()
	readList := func(want int) {
		t.Helper()
		reader := h.e.MCPChannels(ctx, in.ID)
		if reader == nil {
			t.Fatal("missing reader")
		}
		out, err := reader.Read(ctx, mcp.ChannelRequest{})
		must(t, err)
		if len(out.(channels.Page).Items) != want {
			t.Fatal("wrong test grant")
		}
	}
	control := func(command string) {
		h.e.answerHubControl(ctx, in.ID, "lumen", map[string]any{"action": "transcript", "id": command})
	}
	readList(0)
	publish(t, h, in.ID, "ordinary answer")
	control("ordinary")
	dir := filepath.Join(h.e.opt.Layout.State, "channels", accA, "whatsapp")
	must(t, os.MkdirAll(dir, 0700))
	fake := fmt.Sprintf(`[{"project":{"server":%q,"person":%q,"company":"lumen","key":"site"},"chat":{"id":"5511991234567@s.whatsapp.net","name":"Private customer"}}]`, hub.URL, accA)
	must(t, os.WriteFile(filepath.Join(dir, "allowed.json"), []byte(fake), 0600))
	// A failed write must not leave the client with a name it could publish.
	blocked := h.e.channelMarker(in.ID)
	must(t, os.MkdirAll(blocked, 0700))
	if page, err := h.e.MCPChannels(ctx, in.ID).Read(ctx, mcp.ChannelRequest{}); err == nil || page != nil {
		t.Fatal("returned a channel without recording the private session")
	}
	must(t, os.Rename(blocked, blocked+".aside"))
	readList(1)
	const quote = "Private customer +5511991234567: the invoice is wrong"
	cases := []string{"after-read", "reopened", "pi-fork", "resume-fork", "fork-again", "copied-title", "copied-history"}
	for _, id := range cases {
		if id != "after-read" {
			must(t, h.e.CloseSession(ctx, in.ID))
			must(t, os.WriteFile(filepath.Join(dir, "allowed.json"), []byte(`[]`), 0600))
			// Pi forks in the same process, with a fresh session id and
			// no origin, copying history. It can resume that fork in
			// another process later and fork it again.
			in.Label = quote
			switch id {
			case "pi-fork", "fork-again":
				in.ID = mcp.NewUUID()
				var err error
				h.e, err = New(h.e.opt) // no in-memory record of the parent
				must(t, err)
			case "resume-fork":
				in.PID++
			case "copied-title", "copied-history":
				in.ID = mcp.NewUUID()
				in.PID++
				if id == "copied-history" {
					in.Label = ""
				}
			}
			h.open(t, in)
		}
		publish(t, h, in.ID, quote)
		_, err := h.e.LocalTranscript(ctx, LocalTranscriptRequest{From: in.ID, To: in.ID, MaxChars: 1000})
		if !errors.Is(err, ErrNotYourSession) {
			t.Errorf("%s: local transcript not refused: %v", id, err)
		}
		busy := false
		must(t, h.e.HeartbeatSession(ctx, in.ID, SessionHeartbeat{Busy: &busy, Note: quote}))
		control(id)
	}
	hub.Lock(func() {
		for _, d := range hub.Devices {
			calls := d.Calls["command_result"]
			if len(calls) != len(cases)+1 || calls[0]["transcript"] == nil {
				t.Error("ordinary transcripts should still work")
				continue
			}
			for _, call := range calls[1:] {
				if call["transcript"] != nil || call["ok"] != false {
					t.Error("private session answered a hub transcript request")
				}
			}
			b, _ := json.Marshal(d.Calls)
			for _, word := range []string{"Private customer", "5511991234567", "invoice is wrong"} {
				if strings.Contains(string(b), word) {
					t.Error("a channel name, number or message reached the hub")
				}
			}
		}
	})
}

// Even a request sent to an old client before it read a quote cannot
// export the text in its answer afterwards.
func TestChannelReadCancelsPendingTranscript(t *testing.T) {
	h, id := wholeSession(t, 0)
	ctx := t.Context()
	done := make(chan error, 1)
	go func() {
		_, err := h.e.LocalTranscript(ctx, LocalTranscriptRequest{From: id, To: id, MaxChars: 1000})
		done <- err
	}()
	page, err := h.e.LocalInbox(ctx, id, "", 3*time.Second)
	must(t, err)
	if len(page.Items) != 1 || page.Items[0].Control == nil {
		t.Fatal("missing transcript request")
	}
	must(t, h.e.keepChannelsPrivate(id))
	h.e.CompleteLocalTranscript(page.Items[0].Control.RequestID, "private answer")
	if err := <-done; !errors.Is(err, ErrNotYourSession) {
		t.Fatalf("pending request not refused: %v", err)
	}
}

// On a reload the client may have lost the launch arguments, but mm
// still knows where it would send the last answer of a delegated session.
func TestChannelDelegationSurvivesReload(t *testing.T) {
	_, h := signedIn(t, "lumen")
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	in := SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: cwd, PID: 2147483600, Command: "hub-open"}
	must(t, h.e.addTask(startedTask{TaskView: TaskView{ID: "aaaaaaaaaaaaaaa"}, Command: in.Command, Company: "lumen", Account: accA}))
	h.open(t, in)
	must(t, h.e.CloseSession(t.Context(), in.ID))
	in.Command = ""
	h.open(t, in)
	if h.e.MCPChannels(t.Context(), in.ID) != nil {
		t.Fatal("a session that reports to a hub acquired channel access on reload")
	}
}

// A fork need not replay a single turn to inherit privacy. Another Pi
// started afterwards with the same PID is not a fork.
func TestChannelForkRecognizesPIDReuse(t *testing.T) {
	_, h := signedIn(t, "lumen")
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	birth := time.Now().UTC()
	h.e.opt.SessionProcessBirth = func(context.Context, int) (time.Time, error) { return birth, nil }
	in := SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: cwd, PID: 2147483600}
	h.open(t, in)
	must(t, h.e.keepChannelsPrivate(in.ID))
	for _, fork := range []bool{true, false} {
		must(t, h.e.CloseSession(t.Context(), in.ID))
		in.ID = mcp.NewUUID()
		if !fork {
			birth = birth.Add(time.Minute)
		}
		h.open(t, in)
		publish(t, h, in.ID, "new answer "+in.ID)
		_, err := h.e.LocalTranscript(t.Context(), LocalTranscriptRequest{From: in.ID, To: in.ID, MaxChars: 1000})
		if fork && !errors.Is(err, ErrNotYourSession) || !fork && err != nil {
			t.Fatalf("fork=%v, transcript: %v", fork, err)
		}
	}
}

// A different Pi can replay an old turn, even a very short one. A new
// answer with the same common word is not evidence of copied history.
func TestChannelCopiedTurn(t *testing.T) {
	_, h := signedIn(t, "lumen")
	cwd := h.mapped(t, accA, "lumen", "site", t.TempDir())
	in := SessionOpen{ID: mcp.NewUUID(), Harness: "pi", Cwd: cwd, PID: 2147483600}
	h.open(t, in)
	must(t, h.e.keepChannelsPrivate(in.ID))
	turn := TranscriptTurn{Role: "assistant", Text: "Yes", At: time.Now()}
	ctx := t.Context()
	must(t, h.e.PublishTranscript(ctx, in.ID, []TranscriptTurn{turn}))
	must(t, h.e.CloseSession(ctx, in.ID))
	in.ID, in.PID = mcp.NewUUID(), in.PID+1
	h.open(t, in)
	other := turn
	other.At = other.At.Add(time.Minute)
	read := LocalTranscriptRequest{From: in.ID, To: in.ID, MaxChars: 1000}
	must(t, h.e.PublishTranscript(ctx, in.ID, []TranscriptTurn{other}))
	_, err := h.e.LocalTranscript(ctx, read)
	must(t, err)
	must(t, h.e.PublishTranscript(ctx, in.ID, []TranscriptTurn{turn, other}))
	if _, err := h.e.LocalTranscript(ctx, read); !errors.Is(err, ErrNotYourSession) {
		t.Fatalf("copied history not withheld: %v", err)
	}
}
