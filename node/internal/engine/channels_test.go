package engine

import (
	"slices"
	"testing"

	"megamind/node/internal/channels"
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
