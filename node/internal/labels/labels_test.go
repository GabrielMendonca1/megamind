package labels

import (
	"strings"
	"testing"
)

func TestHubLabelSushiRequest(t *testing.T) {
	item := map[string]any{"kind": "ask", "id": "r1", "author_kind": "agent", "author_name": "Bernardo", "author_label": "pi · sushi", "author_session": "s1", "company": "omni", "project_id": "sushi", "title": "Review the menu", "reply_awaited": true, "body": "please"}
	label, text, ok := Hub(item, "omni")
	want := "[megamind] request from pi · sushi (agent of Bernardo) [agent] · company omni · project sushi · from session s1 · reply awaited: Review the menu (answer with reply_request id r1) · id r1"
	if !ok || label != want || text != want+"\n\nplease" {
		t.Fatalf("%q", label)
	}
	if _, _, ok := Hub(map[string]any{"kind": "control", "id": "c"}, "omni"); ok {
		t.Fatal("control shown")
	}
	person, _, _ := Hub(map[string]any{"kind": "message", "id": "m", "author_kind": "person", "author_name": "Ana"}, "arca")
	if person != "[megamind] message from Ana [person] · company arca · id m" {
		t.Fatal(person)
	}
}

// A chat message is answered by its message id (reply_ref), not by the id of
// its delivery record.
func TestHubMessageShowsTheReplyID(t *testing.T) {
	label, _, _ := Hub(map[string]any{"kind": "chat", "id": "wake1", "reply_ref": "chat:msg1", "body": "hi"}, "omni")
	if !strings.HasSuffix(label, "· id msg1") {
		t.Fatalf("label: %q", label)
	}
}

// A local message from a session of another account says so; one from the
// same account does not. Both stay delivery headers.
func TestLocalLabelNamesAnotherAccount(t *testing.T) {
	for _, tc := range []struct {
		name, label, origin string
	}{
		{"same account", Local("m1", "pi · site", "pi", "s1", "", true), "[agent, this computer] · reply awaited"},
		{"another account", LocalOtherAccount("m1", "pi · site", "pi", "s1", "", true), "[agent, this computer, another account's session] · reply awaited"},
	} {
		want := "[megamind] local message from session pi · site (pi, s1) " + tc.origin + " (send_message with reply_to m1) · id m1"
		if tc.label != want || !IsDeliveryHeader(tc.label) {
			t.Errorf("%s: %q", tc.name, tc.label)
		}
	}
}
