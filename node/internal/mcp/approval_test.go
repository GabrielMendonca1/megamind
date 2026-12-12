package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// A token whose consumption cannot be stored is not accepted, and stays
// usable once storage works again.
func TestConsumeApprovalFailsClosed(t *testing.T) {
	state := t.TempDir()
	tok, err := IssueApproval(state, "plan")
	if err != nil {
		t.Fatal(err)
	}
	if err := ConsumeApproval(state, "other", tok); !errors.Is(err, ErrApprovalRejected) {
		t.Fatalf("token accepted for another plan: %v", err)
	}
	blocker := approvalTokenFile(state) + ".tmp"
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ConsumeApproval(state, "plan", tok); err == nil || errors.Is(err, ErrApprovalRejected) {
		t.Fatalf("unstored consumption: %v", err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := ConsumeApproval(state, "plan", tok); err != nil {
		t.Fatalf("stored consumption: %v", err)
	}
	if err := ConsumeApproval(state, "plan", tok); !errors.Is(err, ErrApprovalRejected) {
		t.Fatalf("token reused: %v", err)
	}
}

func TestOnboardApplyRefusesUnrecordedApproval(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("local API called: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(500)
	}))
	defer local.Close()
	verify := errors.New("disk full")
	s := &Server{Local: Endpoint{URL: local.URL, Token: "api"}, Companies: func() []string { return nil },
		VerifyApproval: func(string, string) error { return verify },
		RecordApproval: func(string) error { return nil }}
	call := func() string {
		reply, _ := s.callLocal(context.Background(), CallParams{Name: "onboard_apply", Arguments: map[string]json.RawMessage{"plan_id": raw("plan"), "approval_token": raw("token-0000000000000000")}})
		return string(reply.wire(raw(1)))
	}
	if got := call(); !strings.Contains(got, "approval_record_failed") {
		t.Fatalf("unrecorded approval: %s", got)
	}
	verify = ErrApprovalRejected
	if got := call(); !strings.Contains(got, "approval_required") || !strings.Contains(got, "mm onboard approve") {
		t.Fatalf("rejected approval: %s", got)
	}
}
