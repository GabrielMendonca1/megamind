package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS clients (
 id TEXT PRIMARY KEY, name TEXT NOT NULL, redirects TEXT NOT NULL, refresh INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS hub_clients (endpoint TEXT PRIMARY KEY, id TEXT NOT NULL, registered_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS grants (
 id TEXT PRIMARY KEY, client TEXT NOT NULL REFERENCES clients(id), expires INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS links (
 grant_id TEXT NOT NULL REFERENCES grants(id) ON DELETE CASCADE,
 company TEXT NOT NULL, sealed BLOB NOT NULL, PRIMARY KEY(grant_id, company)
);
CREATE TABLE IF NOT EXISTS hub_refresh_backoff (
 grant_id TEXT NOT NULL, company TEXT NOT NULL, until INTEGER NOT NULL,
 PRIMARY KEY(grant_id,company), FOREIGN KEY(grant_id,company) REFERENCES links(grant_id,company) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS codes (
 hash BLOB PRIMARY KEY, grant_id TEXT NOT NULL REFERENCES grants(id) ON DELETE CASCADE,
 redirect TEXT NOT NULL, challenge TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS tokens (
 hash BLOB PRIMARY KEY, grant_id TEXT NOT NULL REFERENCES grants(id) ON DELETE CASCADE,
 kind TEXT NOT NULL, expires INTEGER NOT NULL, used INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS ssh_audit (
 id INTEGER PRIMARY KEY, timestamp TEXT NOT NULL, hub_user TEXT NOT NULL,
 empresa TEXT NOT NULL, vm TEXT NOT NULL, tool TEXT NOT NULL, command TEXT NOT NULL,
 exit_code INTEGER, duration_ms INTEGER, output_bytes INTEGER
);
CREATE TABLE IF NOT EXISTS vm_event_cursor(company TEXT PRIMARY KEY,id INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS vm_members_removed(company TEXT NOT NULL,user TEXT NOT NULL,rev INTEGER NOT NULL,PRIMARY KEY(company,user));
CREATE TABLE IF NOT EXISTS vm_owners_sync(company TEXT PRIMARY KEY,id INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS vm_exec_audit (
 audit_id INTEGER NOT NULL, phase TEXT NOT NULL CHECK(phase IN ('start','finish')),
 body BLOB NOT NULL, PRIMARY KEY(audit_id,phase)
);
CREATE TRIGGER IF NOT EXISTS vm_exec_audit_no_update BEFORE UPDATE ON vm_exec_audit BEGIN SELECT RAISE(ABORT,'append only'); END;
CREATE TRIGGER IF NOT EXISTS vm_exec_audit_no_delete BEFORE DELETE ON vm_exec_audit BEGIN SELECT RAISE(ABORT,'append only'); END;
CREATE TABLE IF NOT EXISTS vm_activity_outbox(event_id TEXT PRIMARY KEY,company TEXT NOT NULL,body BLOB NOT NULL);
DROP TABLE IF EXISTS whatsapp_confirmations;
DROP TABLE IF EXISTS whatsapp_rate;
CREATE TABLE IF NOT EXISTS whatsapp_destination_rate (
 destination TEXT NOT NULL, at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS wa_destination_window ON whatsapp_destination_rate(destination,at);
CREATE INDEX IF NOT EXISTS wa_destination_expiry ON whatsapp_destination_rate(at);
CREATE TABLE IF NOT EXISTS whatsapp_send_audit (
 id INTEGER PRIMARY KEY, timestamp INTEGER NOT NULL, owner TEXT NOT NULL, tool TEXT NOT NULL,
 recipient TEXT NOT NULL, text_hash TEXT NOT NULL, outcome TEXT NOT NULL, remote_id TEXT
);
CREATE TABLE IF NOT EXISTS client_pending (client TEXT PRIMARY KEY REFERENCES clients(id) ON DELETE CASCADE, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS refreshed_grants (grant_id TEXT PRIMARY KEY REFERENCES grants(id) ON DELETE CASCADE, last INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS whatsapp_audit (
 id INTEGER PRIMARY KEY, timestamp TEXT NOT NULL, hub_user TEXT NOT NULL, empresa TEXT NOT NULL,
 tool TEXT NOT NULL, recipient TEXT NOT NULL, text_hash TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS account_links (
 grant_id TEXT PRIMARY KEY REFERENCES grants(id) ON DELETE CASCADE, sealed BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS account_refresh_lease (grant_id TEXT PRIMARY KEY, holder TEXT NOT NULL, until INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS codes_grant ON codes(grant_id);
CREATE INDEX IF NOT EXISTS tokens_grant ON tokens(grant_id);
CREATE INDEX IF NOT EXISTS grants_expiry ON grants(expires);
CREATE INDEX IF NOT EXISTS grants_client ON grants(client);
CREATE INDEX IF NOT EXISTS tokens_expiry ON tokens(expires);
`

func newBroker(c config) (*broker, error) {
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	dbPath, err := filepath.Abs(c.db)
	if err != nil {
		return nil, err
	}
	// The VM ledger includes exact command text. Set restrictive permissions
	// before opening SQLite (and before it can create any journal sidecars).
	file, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	err = file.Chmod(0600)
	closeErr := file.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	dsn := url.URL{Scheme: "file", Path: dbPath, RawQuery: "_pragma=foreign_keys%281%29&_pragma=busy_timeout%285000%29&_pragma=secure_delete%281%29"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	// One connection serializes short transactions. No HTTP calls inside a transaction.
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema + webhookSchema); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateClientAudience(db, c.publicURL+"/mcp"); err != nil {
		db.Close()
		return nil, err
	}
	b := &broker{config: c, hubCalls: make(chan struct{}, maxHubCalls), identityCalls: make(chan struct{}, 4), db: db, cipher: aead, flows: map[string]*flow{}, states: map[string]hubState{}, catalogs: map[catalogKey]catalogEntry{}, http: &http.Client{
		Timeout: 8 * time.Second,
		// Never forward tokens, authorization codes or verifiers across redirects.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	// Event reads are held by the source up to feedWait: their own client.
	b.webhookHTTP = newWebhookClient()
	b.eventsHTTP = &http.Client{Timeout: feedTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if err := b.migrateSSHAudit(); err != nil {
		db.Close()
		return nil, err
	}
	for i := range b.oauthCalls {
		b.oauthCalls[i] = make(chan struct{}, 4)
		b.refreshCalls[i] = make(chan struct{}, 2)
		for j := range b.hubDCR[i] {
			b.hubDCR[i][j] = make(chan struct{}, 1)
		}
		for j := range b.refresh[i] {
			b.refresh[i][j] = make(chan struct{}, 1)
		}
	}

	return b, nil
}

// Tokens and codes inherit their OAuth client's immutable audience via grants.
func migrateClientAudience(db *sql.DB, legacyAudience string) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('clients') WHERE name='audience'`).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		if _, err := tx.Exec(`ALTER TABLE clients ADD COLUMN audience TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE clients SET audience=?`, legacyAudience); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (b *broker) migrateSSHAudit() error {
	tx, err := b.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	migrate := false
	for _, column := range []struct{ name, kind string }{{"error", "TEXT"}, {"command_hmac", "TEXT"}, {"command_bytes", "INTEGER"}, {"metadata_only", "INTEGER NOT NULL DEFAULT 1"}} {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('ssh_audit') WHERE name=?`, column.name).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE ssh_audit ADD COLUMN ` + column.name + ` ` + column.kind); err != nil {
			return err
		}
		migrate = migrate || column.name == "metadata_only"
	}
	if !migrate {
		return tx.Commit()
	}
	// Original exec HMACs and lengths are preserved. Missing values cannot be
	// reconstructed from the legacy preview and remain NULL.
	for last := int64(0); ; {
		rows, err := tx.Query(`SELECT id,tool,command,command_hmac FROM ssh_audit WHERE id>? AND tool IN ('vm_exec','mac_exec','mac_open','mac_read_file','mac_list_dir') ORDER BY id LIMIT 128`, last)
		if err != nil {
			return err
		}
		type entry struct {
			id            int64
			tool, command string
			hmac          sql.NullString
		}
		var batch []entry
		for rows.Next() {
			var item entry
			if err := rows.Scan(&item.id, &item.tool, &item.command, &item.hmac); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, item)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, item := range batch {
			preview, signature := auditCommand(item.command), item.hmac
			switch item.tool {
			case "mac_open":
				preview = auditRedacted
				if app, ok := legacyAuditArg(item.command, shellCmd("/usr/bin/open", "-a")); ok && appName.MatchString(app) {
					preview = app
				} else if raw, ok := legacyAuditArg(item.command, shellCmd("/usr/bin/open")); ok {
					preview = auditOpenURL(raw)
				}
			case "mac_read_file", "mac_list_dir":
				preview = ""
				signature = sql.NullString{}
				prefix := shellCmd("/bin/ls", "-la")
				if item.tool == "mac_read_file" {
					prefix = shellCmd("/usr/bin/head", "-c", strconv.Itoa(macFileLimit+1))
				}
				raw := item.command
				if item.tool == "mac_read_file" {
					// The last argument was also used by the initial regular-file check.
					if _, suffix, ok := strings.Cut(raw, " ] && "+prefix+" "); ok {
						raw = prefix + " " + suffix
					} else {
						raw = ""
					}
				}
				if value, ok := legacyAuditArg(raw, prefix); ok && strings.HasPrefix(value, "/") && !strings.Contains(value, "[SEGREDO OCULTO]") {
					signature = sql.NullString{String: b.commandHMAC(value), Valid: true}
				}
			}
			if _, err := tx.Exec(`UPDATE ssh_audit SET command=?,command_hmac=? WHERE id=?`, preview, signature, item.id); err != nil {
				return err
			}
			last = item.id
		}
	}
	return tx.Commit()
}

func randomSecret() string {
	var v [32]byte
	rand.Read(v[:])
	return base64.RawURLEncoding.EncodeToString(v[:])
}
func digest(value string) []byte    { h := sha256.Sum256([]byte(value)); return h[:] }
func challenge(value string) string { return base64.RawURLEncoding.EncodeToString(digest(value)) }

func (b *broker) associatedData(grant string, c company) []byte {
	return []byte(b.publicURL + "\x00" + grant + "\x00" + c.ID + "\x00" + c.MCP)
}

func (b *broker) seal(grant string, c company, link hubLink) ([]byte, error) {
	data, err := json.Marshal(link)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, b.cipher.NonceSize())
	rand.Read(nonce)
	return b.cipher.Seal(nonce, nonce, data, b.associatedData(grant, c)), nil
}
func (b *broker) unseal(grant string, c company, data []byte) (link hubLink, err error) {
	n := b.cipher.NonceSize()
	if len(data) < n {
		return link, errors.New("invalid sealed link")
	}
	clear, err := b.cipher.Open(nil, data[:n], data[n:], b.associatedData(grant, c))
	if err != nil {
		return link, err
	}
	err = json.Unmarshal(clear, &link)
	return link, err
}

const expireClients = `DELETE FROM clients WHERE NOT EXISTS(SELECT 1 FROM grants WHERE client=clients.id) AND NOT EXISTS(SELECT 1 FROM client_pending WHERE client=clients.id AND created>?) AND id NOT IN (SELECT value FROM json_each(?))`

// Caller holds flowMu through DCR changes.
func (b *broker) openClients(now time.Time) string {
	b.expireFlows(now)
	ids := []string{}
	for _, f := range b.flows {
		ids = append(ids, f.client)
	}
	raw, _ := json.Marshal(ids)
	return string(raw)
}

func (b *broker) sweep(ctx context.Context, now time.Time) {
	b.flowMu.Lock()
	protected := b.openClients(now)

	// Refresh replay markers have a bounded TTL, independent of active refresh tokens.
	_, _ = b.db.ExecContext(ctx, `DELETE FROM grants WHERE expires<=?;`, now.Unix())
	_, _ = b.db.ExecContext(ctx, `DELETE FROM hub_refresh_backoff WHERE until<=?`, now.UnixMilli())
	_, _ = b.db.ExecContext(ctx, `DELETE FROM tokens WHERE expires<=?;`, now.Unix())
	_, _ = b.db.ExecContext(ctx, expireClients, now.Add(-time.Hour).Unix(), protected)
	b.flowMu.Unlock()
	_, _ = b.db.ExecContext(ctx, `DELETE FROM whatsapp_destination_rate WHERE at<=?`, now.Add(-time.Hour).UnixMilli())
	retention := now.Add(-90 * 24 * time.Hour)
	for _, stmt := range []struct {
		sql    string
		cutoff any
	}{
		{`DELETE FROM whatsapp_send_audit WHERE timestamp<=?`, retention.Unix()},
		{`DELETE FROM ssh_audit WHERE julianday(timestamp)<=julianday(?)`, retention.UTC().Format(time.RFC3339Nano)},
		{`DELETE FROM whatsapp_audit WHERE julianday(timestamp)<=julianday(?)`, retention.UTC().Format(time.RFC3339Nano)},
	} {
		if _, err := b.db.ExecContext(ctx, stmt.sql, stmt.cutoff); err != nil && ctx.Err() == nil {
			b.auditPurgeErrors.Add(1)
			log.Print("falha no expurgo da auditoria do broker")
		}
	}

}

func (b *broker) clean(ctx context.Context) {
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		b.sweep(ctx, time.Now())
		for {
			select {
			case <-tick.C:
				b.sweep(ctx, time.Now())
			case <-ctx.Done():
				return
			}
		}
	}()
}
