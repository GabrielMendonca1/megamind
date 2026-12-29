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
