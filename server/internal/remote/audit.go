package remote

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Schema is the audit of the machines, in the server's database. It keeps no
// output, no message text and no whole command of a Mac.
const Schema = `
CREATE TABLE IF NOT EXISTS ssh_audit (
 id INTEGER PRIMARY KEY, at INTEGER NOT NULL, account TEXT NOT NULL, connection TEXT NOT NULL, company TEXT NOT NULL,
 target TEXT NOT NULL, tool TEXT NOT NULL, command TEXT NOT NULL, command_hmac TEXT, command_bytes INTEGER,
 exit_code INTEGER, duration_ms INTEGER, output_bytes INTEGER, error TEXT
);
CREATE INDEX IF NOT EXISTS ssh_audit_at ON ssh_audit(at);
CREATE TABLE IF NOT EXISTS whatsapp_sends (destination TEXT NOT NULL, at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS whatsapp_sends_window ON whatsapp_sends(destination,at);
CREATE TABLE IF NOT EXISTS whatsapp_audit (
 id INTEGER PRIMARY KEY, at INTEGER NOT NULL, account TEXT NOT NULL, connection TEXT NOT NULL, tool TEXT NOT NULL,
 recipient TEXT NOT NULL, text_hash TEXT NOT NULL, outcome TEXT NOT NULL, remote_id TEXT
);
CREATE INDEX IF NOT EXISTS whatsapp_audit_at ON whatsapp_audit(at);
`

const auditKept = 90 * 24 * time.Hour

// Expire deletes audit rows past their retention.
func (t *Targets) Expire(now time.Time) error {
	for _, q := range []struct {
		text string
		at   int64
	}{
		{`DELETE FROM ssh_audit WHERE at<=?`, now.Add(-auditKept).Unix()},
		{`DELETE FROM whatsapp_audit WHERE at<=?`, now.Add(-auditKept).Unix()},
		{`DELETE FROM whatsapp_sends WHERE at<=?`, now.Add(-time.Hour).UnixMilli()},
	} {
		if _, err := t.db.Exec(q.text, q.at); err != nil {
			return err
		}
	}
	return nil
}

const auditRedacted = "[redigido]"

var (
	auditExecutable = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,32}$`)
	auditHostname   = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}$`)
	secretText      = regexp.MustCompile(`(?i)\b(?:gh[pousr]_[a-z0-9_]+|github_pat_[a-z0-9_]+|sk-[a-z0-9_-]+|AKIA[A-Z0-9]{16}|Bearer[ \t]+[a-z0-9._~+/=-]+|(?:password|senha|token)\s*=\s*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s;]+))`)
)

func redactSecrets(s string) string { return secretText.ReplaceAllString(s, "[SEGREDO OCULTO]") }

func auditCommand(command string) string {
	for word := range strings.FieldsSeq(redactSecrets(command)) {
		if auditExecutable.MatchString(word) {
			return word
		}
		break
	}
	return auditRedacted
}

func auditOpenURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return auditRedacted
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ":") {
		host = "[" + ip.String() + "]"
	} else if !auditHostname.MatchString(host) {
		return auditRedacted
	}
	return u.Scheme + "://" + host
}

func (t *Targets) commandHMAC(command string) string {
	mac := hmac.New(sha256.New, t.key)
	mac.Write([]byte(command))
	return hex.EncodeToString(mac.Sum(nil))
}

func digest(text string) string { h := sha256.Sum256([]byte(text)); return hex.EncodeToString(h[:]) }

func entryID() string {
	b := make([]byte, 24)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// audited is one operation being audited. A command on a company's machine is
// also in the company's own history, whole, before it starts.
type audited struct {
	id      int64
	started time.Time
	command Command
}

func (t *Targets) begin(ctx context.Context, a Actor, target, tool, command string, args map[string]any) (audited, error) {
	e := audited{started: time.Now()}
	var signature, size any
	var preview string
	switch tool {
	case "vm_exec", "mac_exec":
		signature, size = t.commandHMAC(command), len(command)
		preview = auditCommand(command)
	case "mac_open":
		if app, ok := args["app"].(string); ok && appName.MatchString(app) {
			preview = app
		} else {
			raw, _ := args["url"].(string)
			preview = auditOpenURL(raw)
		}
	case "mac_read_file", "mac_list_dir":
		value, _ := args["caminho"].(string)
		signature = t.commandHMAC(value)
	default:
		preview = redactSecrets(command)
	}
	row, err := t.db.ExecContext(ctx, `INSERT INTO ssh_audit(at,account,connection,company,target,tool,command,command_hmac,command_bytes) VALUES(?,?,?,?,?,?,?,?,?)`,
		e.started.Unix(), a.Account, a.Connection, a.Company, target, tool, preview, signature, size)
	if err != nil {
		return e, err
	}
	if e.id, err = row.LastInsertId(); err != nil {
		return e, err
	}
	if tool == "vm_exec" {
		id := entryID()
		e.command = Command{ID: id, Execution: id, Machine: target, Command: command, Preview: preview, HMAC: signature.(string), Started: e.started}
		return e, a.Record(e.command)
	}
	return e, nil
}

// finish completes the audit even when the request was cancelled.
func (t *Targets) finish(a Actor, e audited, r sshResult) error {
	if e.command.ID != "" {
		c := e.command
		c.ID, c.Ended, c.ExitCode = entryID(), time.Now(), r.ExitCode
		if err := a.Record(c); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	_, err := t.db.ExecContext(ctx, `UPDATE ssh_audit SET exit_code=?,duration_ms=?,output_bytes=?,error=? WHERE id=?`, r.ExitCode, time.Since(e.started).Milliseconds(), r.Bytes, r.Problem, e.id)
	return err
}
