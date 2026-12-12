package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type companyOps struct {
	mu      sync.Mutex
	streams map[string]bool
	running map[string]map[*vmAdmission]context.CancelFunc
}

type vmAdmission struct {
	actor    remoteActor
	enforced bool
}

var errVMNotAuthorized = errors.New("VM não autorizada: associação ativa não verificada no hub.")

func (b *broker) serviceRequest(ctx context.Context, c company, method, path string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.Issuer+c.Prefix+"/broker/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.serviceTokens[c.ID])
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

type vmMembership struct {
	active, enforced bool
	rev              int64
}

func (b *broker) checkVMMembership(ctx context.Context, a remoteActor) (vmMembership, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"user": a.id})
	req, err := b.serviceRequest(ctx, a.company, "POST", "check", body)
	if err != nil {
		return vmMembership{}, err
	}
	res, err := b.http.Do(req)
	if err != nil {
		return vmMembership{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return vmMembership{}, errVMNotAuthorized
	}
	enforced, err := strconv.ParseBool(res.Header.Get("X-Megamind-Directory-Enforced"))
	if err != nil {
		return vmMembership{}, err
	}
	var view struct {
		Active *bool  `json:"active"`
		Rev    *int64 `json:"rev"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&view); err != nil || view.Active == nil || view.Rev == nil || *view.Rev < 0 {
		return vmMembership{}, errVMNotAuthorized
	}
	return vmMembership{*view.Active, enforced, *view.Rev}, nil
}

func (b *broker) authorizeVM(ctx context.Context, grant string, a remoteActor) (vmMembership, error) {
	legacy := slices.Contains(b.remote.operators[a.company.ID], a.id)
	if b.serviceTokens[a.company.ID] != "" {
		view, err := b.checkVMMembership(ctx, a)
		if err != nil {
			return view, errVMNotAuthorized
		}
		if view.enforced {
			if !view.active {
				return view, errVMNotAuthorized
			}
			return view, nil
		}
	}
	if !legacy {
		return vmMembership{}, errVMNotAuthorized
	}
	_, err := b.liveRemoteActor(ctx, grant, []remoteActor{a})
	return vmMembership{}, err
}

// Install the cancellation handle before starting the live check. Removal,
// disconnect and admission share this lock; no network calls hold it.
func (b *broker) admitVM(ctx context.Context, grant string, a remoteActor) (context.Context, func(), bool, error) {
	run, cancel := context.WithCancel(ctx)
	op := &vmAdmission{actor: a}
	b.ops.mu.Lock()
	if b.ops.running == nil {
		b.ops.running = map[string]map[*vmAdmission]context.CancelFunc{}
	}
	if b.ops.running[a.key()] == nil {
		b.ops.running[a.key()] = map[*vmAdmission]context.CancelFunc{}
	}
	b.ops.running[a.key()][op] = cancel
	b.ops.mu.Unlock()
	done := func() {
		cancel()
		b.ops.mu.Lock()
		defer b.ops.mu.Unlock()
		delete(b.ops.running[a.key()], op)
		if len(b.ops.running[a.key()]) == 0 {
			delete(b.ops.running, a.key())
		}
	}
	view, err := b.authorizeVM(run, grant, a)
	if err == nil {
		b.ops.mu.Lock()
		op.enforced = view.enforced
		if view.enforced {
			var removed int64
			found := b.db.QueryRowContext(run, `SELECT rev FROM vm_members_removed WHERE company=? AND user=?`, a.company.ID, a.id).Scan(&removed)
			if !b.ops.streams[a.company.ID] || (found == nil && view.rev <= removed) || (found != nil && !errors.Is(found, sql.ErrNoRows)) {
				err = errVMNotAuthorized
			}
		}
		if run.Err() != nil {
			err = errVMNotAuthorized
		}
		b.ops.mu.Unlock()
	}
	if err != nil {
		done()
		return nil, nil, false, err
	}
	return run, done, view.enforced, nil
}

func (b *broker) companyVMSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("tenant")
	token := b.serviceTokens[id]
	if token == "" {
		http.NotFound(w, r)
		return
	}
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || subtle.ConstantTimeCompare(digest(raw), digest(token)) != 1 {
		http.Error(w, "Unauthorized", 401)
		return
	}
	out := []map[string]string{}
	for _, v := range b.remote.vms {
		if v.Company != id {
			continue
		}
		label := v.Label
		if label == "" {
			label = v.ID
		}
		out = append(out, map[string]string{"id": v.ref(), "label": label})
	}
	sendJSON(w, 200, out)
}

func (b *broker) vmStreamReady(tenant string, ready bool) {
	b.ops.mu.Lock()
	defer b.ops.mu.Unlock()
	if b.ops.streams == nil {
		b.ops.streams = map[string]bool{}
	}
	b.ops.streams[tenant] = ready
	if !ready {
		for _, ops := range b.ops.running {
			for op, cancel := range ops {
				if op.actor.company.ID == tenant && op.enforced {
					cancel()
				}
			}
		}
	}
}

func (b *broker) vmRemoved(ctx context.Context, c company, id int64, user string, rev int64) error {
	b.ops.mu.Lock()
	defer b.ops.mu.Unlock()
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := tx.ExecContext(ctx, `INSERT INTO vm_members_removed(company,user,rev) VALUES(?,?,?) ON CONFLICT(company,user) DO UPDATE SET rev=excluded.rev WHERE excluded.rev>rev`, c.ID, user, rev)
	if err != nil {
		return err
	}
	changed, err := p.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO vm_event_cursor(company,id) VALUES(?,?) ON CONFLICT(company) DO UPDATE SET id=max(id,excluded.id)`, c.ID, id); err != nil {
		return err
	}
	if changed > 0 && b.ownersSync[c.ID] != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO vm_owners_sync(company,id) VALUES(?,?) ON CONFLICT(company) DO UPDATE SET id=max(id,excluded.id)`, c.ID, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if changed > 0 {
		for _, cancel := range b.ops.running[c.ID+":"+user] {
			cancel()
		}
	}
	return nil
}

func (b *broker) followVMEvents(ctx context.Context, c company) error {
	var cursor int64
	if err := b.db.QueryRowContext(ctx, `SELECT id FROM vm_event_cursor WHERE company=?`, c.ID).Scan(&cursor); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer b.vmStreamReady(c.ID, false)
	req, err := b.serviceRequest(ctx, c, "GET", "events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if cursor > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(cursor, 10))
	}
	// Heartbeats are at 1s. Losing the removal channel revokes active enforced
	// admissions even if the TCP connection has not detected the failure.
	idle := time.AfterFunc(4*time.Second, cancel)
	defer idle.Stop()
	client := *b.http
	client.Timeout = 0
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		return errVMNotAuthorized
	}
	scan := bufio.NewScanner(res.Body)
	scan.Buffer(make([]byte, 2048), 8192)
	var event, id, data string
	for scan.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		idle.Reset(4 * time.Second)
		line := scan.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case line == "":
			switch event {
			case "ready":
				b.vmStreamReady(c.ID, true)
			case "member_removed":
				n, err := strconv.ParseInt(id, 10, 64)
				var payload struct {
					User string `json:"user"`
					Rev  int64  `json:"rev"`
				}
				if err != nil || n <= cursor || json.Unmarshal([]byte(data), &payload) != nil || !hubUserID.MatchString(payload.User) || payload.Rev <= 0 {
					return errors.New("invalid member_removed event")
				}
				if err := b.vmRemoved(ctx, c, n, payload.User, payload.Rev); err != nil {
					return err
				}
				cursor = n
			}
			event, id, data = "", "", ""
		}
	}
	return scan.Err()
}

func (b *broker) startCompanyOps(ctx context.Context) {
	for _, c := range b.companies {
		if b.serviceTokens[c.ID] == "" {
			continue
		}
		go func() {
			for ctx.Err() == nil {
				_ = b.followVMEvents(ctx, c)
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		}()
		go func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for ctx.Err() == nil {
				b.deliverVMActivity(ctx, c)
				b.reconcileOwners(ctx, c)
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		}()
	}
}

func (b *broker) reconcileOwners(ctx context.Context, c company) {
	path := b.ownersSync[c.ID]
	if path == "" {
		return
	}
	var id int64
	if b.db.QueryRowContext(ctx, `SELECT id FROM vm_owners_sync WHERE company=?`, c.ID).Scan(&id) != nil {
		return
	}
	run, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if exec.CommandContext(run, path).Run() == nil {
		_, _ = b.db.ExecContext(ctx, `DELETE FROM vm_owners_sync WHERE company=? AND id=?`, c.ID, id)
	}
}

type vmActivity struct {
	ID        string `json:"event_id"`
	User      string `json:"user"`
	VM        string `json:"vm"`
	Preview   string `json:"preview"`
	HMAC      string `json:"hmac"`
	Created   string `json:"created"`
	Execution string `json:"execution_id,omitempty"`
	Company   string `json:"company,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Command   string `json:"command,omitempty"`
	Ended     string `json:"ended,omitempty"`
	ExitCode  *int   `json:"exit_code"`
}

func (b *broker) deliverVMActivity(ctx context.Context, c company) {
	for range 32 {
		var id string
		var body []byte
		if b.db.QueryRowContext(ctx, `SELECT event_id,body FROM vm_activity_outbox WHERE company=? ORDER BY rowid LIMIT 1`, c.ID).Scan(&id, &body) != nil {
			return
		}
		if err := b.postVMActivity(ctx, c, body); err != nil {
			return
		}
		if _, err := b.db.ExecContext(ctx, `DELETE FROM vm_activity_outbox WHERE event_id=?`, id); err != nil {
			return
		}
	}
}
func (b *broker) postVMActivity(ctx context.Context, c company, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := b.serviceRequest(ctx, c, "POST", "activity", body)
	if err != nil {
		return err
	}
	res, err := b.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("hub activity: HTTP %d", res.StatusCode)
	}
	_, err = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	return err
}
