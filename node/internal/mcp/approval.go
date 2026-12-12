package mcp

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ApprovalTTL is how long an approval token stays valid.
const ApprovalTTL = 10 * time.Minute

var approvalMu sync.Mutex

type approvalEntry struct {
	PlanID    string    `json:"plan_id"`
	TokenHash string    `json:"token_hash"`
	ExpiresAt time.Time `json:"expires_at"`
}

func hashApprovalToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func approvalTokenFile(state string) string {
	return filepath.Join(state, "mcp-onboard-tokens.json")
}

// ApproveCommand is the terminal command that issues an approval token.
const ApproveCommand = "mm onboard approve <plan_id>"

// ErrApprovalRejected means the token is missing, unknown, expired, already
// used or issued for another plan.
var ErrApprovalRejected = errors.New("approval token rejected")

// IssueApproval mints a single-use, plan-bound out-of-band approval token
// stored hashed in the private daemon state directory (0600). Only the local
// API route behind mm onboard approve calls this; MCP tools never mint
// tokens.
func IssueApproval(state, planID string) (string, error) {
	if planID == "" || len(planID) > 128 {
		return "", errors.New("invalid plan ID")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	now := time.Now().UTC()

	approvalMu.Lock()
	defer approvalMu.Unlock()
	entries := loadApprovalTokens(state, now)
	entries = append(entries, approvalEntry{
		PlanID:    planID,
		TokenHash: hashApprovalToken(token),
		ExpiresAt: now.Add(ApprovalTTL),
	})
	if err := saveApprovalTokens(state, entries); err != nil {
		return "", err
	}
	return token, nil
}

// ConsumeApproval verifies and consumes a single-use out-of-band approval
// token issued for planID. It succeeds only once the consumption is stored;
// if it cannot be stored it returns that error and the apply must not run.
func ConsumeApproval(state, planID, token string) error {
	if planID == "" || len(planID) > 128 || len(token) < 16 || len(token) > 256 {
		return ErrApprovalRejected
	}
	wantHash := hashApprovalToken(token)
	now := time.Now().UTC()

	approvalMu.Lock()
	defer approvalMu.Unlock()
	entries := loadApprovalTokens(state, now)
	kept := entries[:0]
	matched := false
	for _, e := range entries {
		if !matched && e.PlanID == planID && subtle.ConstantTimeCompare([]byte(e.TokenHash), []byte(wantHash)) == 1 {
			matched = true
			continue
		}
		kept = append(kept, e)
	}
	if !matched {
		return ErrApprovalRejected
	}
	return saveApprovalTokens(state, kept)
}

func loadApprovalTokens(state string, now time.Time) []approvalEntry {
	data, err := os.ReadFile(approvalTokenFile(state))
	if err != nil {
		return nil
	}
	var all []approvalEntry
	if json.Unmarshal(data, &all) != nil {
		return nil
	}
	live := all[:0]
	for _, e := range all {
		if e.ExpiresAt.After(now) {
			live = append(live, e)
		}
	}
	return live
}

func saveApprovalTokens(state string, entries []approvalEntry) error {
	if err := os.MkdirAll(state, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	tmp := approvalTokenFile(state) + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, approvalTokenFile(state))
}

// RecordApproval appends a client attestation to an audit file in the private
// daemon state directory. It does not imply the proposed apply succeeded.
func RecordApproval(state, planID string) error {
	if len(planID) > 128 {
		return errors.New("invalid plan ID")
	}
	f, err := os.OpenFile(filepath.Join(state, "mcp-onboard-approvals.jsonl"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(object{"at": time.Now().UTC(), "plan_id": planID, "approved_by_user": true}); err != nil {
		return err
	}
	return f.Sync()
}
