package api

import (
	"os"
	"slices"
	"testing"

	"megamind/node/internal/engine"
)

const spaceTestID = "abcdefghijklmno"

type spaceWire struct {
	State, Company, Reason string
	SpaceID                string `json:"space_id"`
}

func openWithSpace(t *testing.T, c *Client, id, cwd, space string) (opened struct {
	Hub   struct{ State, Error string }
	Space *spaceWire
}) {
	t.Helper()
	body := map[string]any{"session_id": id, "cwd": cwd, "pid": os.Getpid(), "harness": "pi"}
	if space != "" {
		body["space"] = space
	}
	sessionCall(t, c, "POST", "/v1/sessions", body, &opened)
	return
}

func TestSessionSpaceLinksThroughHub(t *testing.T) {
	c, _, hub, _ := start(t)
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	hub.Lock(func() { hub.HelloFeatures = []string{"held_delivery", engine.SpaceSessionsFeature} })

	var status struct{ Features []string }
	sessionCall(t, c, "GET", "/v1/status", nil, &status)
	if !slices.Contains(status.Features, engine.SpaceSessionsFeature) {
		t.Fatalf("mm does not announce %s: %v", engine.SpaceSessionsFeature, status.Features)
	}

	opened := openWithSpace(t, c, sessionA, cwd, "lumen:"+spaceTestID)
	if opened.Hub.State != "mirrored" || opened.Space == nil || *opened.Space != (spaceWire{State: "linked", Company: "lumen", SpaceID: spaceTestID}) {
		t.Fatalf("open: %+v %+v", opened, opened.Space)
	}
	var space spaceWire
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionA+"/space", nil, &space)
	var identity struct{ Space spaceWire }
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionA, nil, &identity)
	if space.State != "linked" || identity.Space != space {
		t.Fatalf("space view: %+v / %+v", space, identity.Space)
	}
	// Every later hello of the session repeats space_id.
	sessionCall(t, c, "PUT", "/v1/sessions/"+sessionA, map[string]any{"busy": true}, nil)
	hub.Lock(func() {
		for _, d := range hub.Devices {
			last := d.Hellos[len(d.Hellos)-1]
			if last["session_id"] != sessionA || last["space_id"] != spaceTestID || last["project_id"] != "site" {
				t.Errorf("heartbeat hello: %v", last)
			}
		}
	})
	var companies []struct {
		Slug     string
		Features []string
	}
	sessionCall(t, c, "GET", "/v1/companies", nil, &companies)
	if len(companies) != 1 || !slices.Contains(companies[0].Features, engine.SpaceSessionsFeature) {
		t.Fatalf("company features: %+v", companies)
	}

	// Without the field: no space in the open response, state none.
	plain := openWithSpace(t, c, sessionB, cwd, "")
	if plain.Space != nil {
		t.Fatalf("unexpected space: %+v", plain.Space)
	}
	space = spaceWire{}
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionB+"/space", nil, &space)
	if space != (spaceWire{State: "none"}) {
		t.Fatalf("none: %+v", space)
	}
	hub.Lock(func() {
		for _, d := range hub.Devices {
			for _, h := range d.Hellos {
				if _, has := h["space_id"]; has && h["session_id"] == sessionB {
					t.Errorf("space_id sent without a hint: %v", h)
				}
			}
		}
	})
}

func TestSessionSpaceRejectionsNeverFailRegistration(t *testing.T) {
	for _, tc := range []struct {
		name, hint, refusal, refusalReason, reason string
		features                                   []string
	}{
		{name: "malformed", hint: "lumen:Not-An-Id", reason: "invalid_space", features: []string{engine.SpaceSessionsFeature}},
		{name: "other account", hint: "other:" + spaceTestID, reason: "account_mismatch", features: []string{engine.SpaceSessionsFeature}},
		{name: "old hub", hint: "lumen:" + spaceTestID, reason: "unsupported"},
		{name: "not member", hint: "lumen:" + spaceTestID, refusal: "space_forbidden", refusalReason: "not_member", reason: "not_member", features: []string{engine.SpaceSessionsFeature}},
		{name: "project", hint: "lumen:" + spaceTestID, refusal: "space_forbidden", refusalReason: "project_mismatch", reason: "project_mismatch", features: []string{engine.SpaceSessionsFeature}},
		{name: "guest", hint: "lumen:" + spaceTestID, refusal: "space_forbidden", refusalReason: "guest", reason: "guest", features: []string{engine.SpaceSessionsFeature}},
		{name: "locked", hint: "lumen:" + spaceTestID, refusal: "space_locked", reason: "space_locked", features: []string{engine.SpaceSessionsFeature}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, hub, _ := start(t)
			cwd := t.TempDir()
			signInMappedSession(t, c, cwd)
			hub.Lock(func() {
				hub.HelloFeatures = tc.features
				hub.SpaceRefusal, hub.SpaceRefusalReason = tc.refusal, tc.refusalReason
			})
			opened := openWithSpace(t, c, sessionA, cwd, tc.hint)
			if opened.Hub.State != "mirrored" || opened.Space == nil || opened.Space.State != "rejected" || opened.Space.Reason != tc.reason {
				t.Fatalf("open: %+v %+v", opened, opened.Space)
			}
			// Rejected is final: later hellos carry no space_id.
			sessionCall(t, c, "PUT", "/v1/sessions/"+sessionA, map[string]any{"busy": false}, nil)
			hub.Lock(func() {
				for _, d := range hub.Devices {
					if last := d.Hellos[len(d.Hellos)-1]; last["space_id"] != nil {
						t.Errorf("space_id after rejection: %v", last)
					}
				}
			})
		})
	}
}

func TestSessionSpaceUnmappedFolderIsProjectMismatch(t *testing.T) {
	c, _, hub, _ := start(t)
	signInMappedSession(t, c, t.TempDir())
	hub.Lock(func() { hub.HelloFeatures = []string{engine.SpaceSessionsFeature} })
	opened := openWithSpace(t, c, sessionA, t.TempDir(), "lumen:"+spaceTestID)
	if opened.Space == nil || opened.Space.State != "rejected" || opened.Space.Reason != "project_mismatch" {
		t.Fatalf("open: %+v", opened.Space)
	}
}

func TestSessionSpaceRevokedAfterLink(t *testing.T) {
	c, _, hub, _ := start(t)
	cwd := t.TempDir()
	signInMappedSession(t, c, cwd)
	hub.Lock(func() { hub.HelloFeatures = []string{engine.SpaceSessionsFeature} })
	if opened := openWithSpace(t, c, sessionA, cwd, "lumen:"+spaceTestID); opened.Space.State != "linked" {
		t.Fatalf("open: %+v", opened.Space)
	}
	hub.Lock(func() { hub.SpaceRefusal, hub.SpaceRefusalReason = "space_forbidden", "not_member" })
	sessionCall(t, c, "PUT", "/v1/sessions/"+sessionA, map[string]any{"busy": true}, nil)
	var space spaceWire
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionA+"/space", nil, &space)
	if space.State != "rejected" || space.Reason != "not_member" {
		t.Fatalf("revoked: %+v", space)
	}
	var identity struct{ Hub struct{ State string } }
	sessionCall(t, c, "GET", "/v1/sessions/"+sessionA, nil, &identity)
	if identity.Hub.State != "mirrored" {
		t.Fatalf("revocation must not drop presence: %+v", identity)
	}
}
