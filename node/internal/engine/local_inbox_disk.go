package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"megamind/node/internal/fsx"
	"megamind/node/internal/redact"
)

type storedLocalInbox struct {
	PID     int               `json:"pid"`
	Birth   time.Time         `json:"pid_birth"`
	Account string            `json:"account"`
	Key     string            `json:"key"`
	Next    uint64            `json:"next"`
	Issued  uint64            `json:"issued"`
	Acked   uint64            `json:"acked"`
	Items   []storedLocalItem `json:"items"`
}
type storedLocalItem struct {
	Seq       uint64         `json:"seq"`
	Message   LocalInboxItem `json:"message"`
	WorkerSeq int            `json:"worker_seq,omitempty"`
}

func (e *Engine) inboxPath(id string) string {
	return filepath.Join(e.opt.Layout.State, "local-inbox", id+".json")
}

// Inbox messages and cursors outlive a daemon process. Transcript controls
// only exist while their caller is waiting and never go to disk.
func (e *Engine) saveLocalInbox(s *localSessionState, items []LocalInboxItem, issued, acked uint64) error {
	birth := s.knownBirth()
	data := storedLocalInbox{PID: s.in.PID, Birth: birth, Account: s.account, Key: s.cursorKey, Next: s.nextItem, Issued: issued, Acked: acked}
	for _, item := range items {
		if item.Control == nil {
			data.Items = append(data.Items, storedLocalItem{item.seq, item, item.workerSeq})
		}
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return fsx.WriteFile(e.inboxPath(s.in.ID), raw)
}

func readStoredInbox(path string) (data storedLocalInbox, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return data, err
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<20 {
		return data, fmt.Errorf("invalid local inbox file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return data, err
	}
	err = json.Unmarshal(raw, &data)
	return data, err
}

func (e *Engine) deleteLocalInbox(id string) error {
	err := os.Remove(e.inboxPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Live processes may resume their inbox after a daemon crash. Files from
// exited processes, another account, or pre-identity formats are orphans.
func (e *Engine) gcLocalInboxes() {
	dir := filepath.Dir(e.inboxPath(""))
	entries, err := os.ReadDir(dir)
	if err != nil {
		e.logf("mm: local inbox GC: %v", err)
		return
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !originSessionID.MatchString(id) {
			continue
		}
		data, err := readStoredInbox(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		if data.PID > 0 && data.PID <= math.MaxInt32 && data.Account == e.st.Active {
			p, err := e.process(context.Background(), data.PID)
			if !errors.Is(err, os.ErrProcessDone) && (err != nil || p.birth.IsZero() || data.Birth.IsZero() || p.birth.Equal(data.Birth)) {
				continue
			}
		}
		if err := e.deleteLocalInbox(id); err != nil {
			e.logf("mm: local inbox GC: %v", err)
		}
	}
}

func (e *Engine) loadLocalInbox(s *localSessionState, lookupErr error) error {
	data, err := readStoredInbox(e.inboxPath(s.in.ID))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// A different PID is a different process whatever its birth says; an
	// unknown birth only spares the same PID.
	if data.Account != s.account || data.PID != s.in.PID || errors.Is(lookupErr, os.ErrProcessDone) || (!s.birth.IsZero() && !data.Birth.IsZero() && !s.birth.Equal(data.Birth)) {
		return e.deleteLocalInbox(s.in.ID)
	}

	// Preserve the last known birth if this lookup could not verify it.
	if data.PID == s.in.PID {
		s.inboxBirth = data.Birth
	}
	if !localMessageID.MatchString(data.Key) || data.Acked > data.Issued || data.Issued > data.Next || len(data.Items) > maxLocalPending {
		return fmt.Errorf("invalid local inbox state")
	}
	previous := data.Acked
	for _, item := range data.Items {
		if item.Seq <= previous || item.Seq > data.Next || item.Message.Control != nil {
			return fmt.Errorf("invalid local inbox item")
		}
		item.Message.seq, item.Message.workerSeq = item.Seq, item.WorkerSeq
		if answer := item.Message.Result; answer != nil { // written by an older mm
			item.Message.Body, answer.Text = redact.Text(item.Message.Body), redact.Text(answer.Text)
		}
		s.inbox = append(s.inbox, item.Message)
		previous = item.Seq
	}
	s.cursorKey, s.nextItem, s.issued, s.acked = data.Key, data.Next, data.Issued, data.Acked
	return nil
}
