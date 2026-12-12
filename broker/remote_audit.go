package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const auditRedacted = "[redigido]"

var auditExecutable = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,32}$`)
var auditHostname = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}$`)

func auditCommand(command string) string {
	fields := strings.Fields(redactSecrets(command))
	if len(fields) == 0 || !auditExecutable.MatchString(fields[0]) {
		return auditRedacted
	}
	return fields[0]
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

// Decode only the exact shellCmd quoting emitted by older versions. Do not
// attempt to interpret unknown shell syntax or recover data already redacted.
func legacyAuditArg(command, prefix string) (string, bool) {
	if !strings.HasPrefix(command, prefix+" ") {
		return "", false
	}
	raw := strings.TrimPrefix(command, prefix+" ")
	if len(raw) < 2 || raw[0] != '\'' || raw[len(raw)-1] != '\'' {
		return "", false
	}
	value := strings.ReplaceAll(raw[1:len(raw)-1], `'"'"'`, "'")
	return value, shellCmd(value) == raw
}

func (b *broker) commandHMAC(command string) string {
	derivation := hmac.New(sha256.New, b.key)
	derivation.Write([]byte("megamind/broker/ssh-audit-hmac/v1"))
	mac := hmac.New(sha256.New, derivation.Sum(nil))
	mac.Write([]byte(command))
	return hex.EncodeToString(mac.Sum(nil))
}

func (b *broker) beginRemoteAudit(ctx context.Context, actor remoteActor, target, tool, command string, args map[string]any) (int64, time.Time, error) {
	started := time.Now()
	var signature, size any
	preview := redactSecrets(command)
	switch tool {
	case "vm_exec", "mac_exec":
		signature, size = b.commandHMAC(command), len(command)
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
		signature = b.commandHMAC(value)
		preview = ""
	}
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, started, err
	}
	defer tx.Rollback()
	row, err := tx.ExecContext(ctx, `INSERT INTO ssh_audit(id,timestamp,hub_user,empresa,vm,tool,command,command_hmac,command_bytes) VALUES((SELECT max(COALESCE((SELECT max(id) FROM ssh_audit),0),COALESCE((SELECT max(audit_id) FROM vm_exec_audit),0))+1),?,?,?,?,?,?,?,?)`,
		started.UTC().Format(time.RFC3339Nano), actor.id, actor.company.ID, target, tool, preview, signature, size)
	if err != nil {
		return 0, started, err
	}
	id, err := row.LastInsertId()
	if err != nil {
		return 0, started, err
	}
	if tool == "vm_exec" {
		event := vmActivity{ID: randomSecret(), User: actor.id, VM: target, Preview: preview, HMAC: signature.(string), Created: started.UTC().Format(time.RFC3339Nano), Company: actor.company.ID, Phase: "start", Command: command}
		event.Execution = event.ID
		if err := b.appendVMExec(ctx, tx, id, event); err != nil {
			return 0, started, err
		}
	}
	return id, started, tx.Commit()
}

func (b *broker) appendVMExec(ctx context.Context, tx *sql.Tx, id int64, event vmActivity) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO vm_exec_audit VALUES(?,?,?)`, id, event.Phase, data); err != nil {
		return err
	}
	// Persist even before a legacy company's service route is configured;
	// the delivery worker can drain these records once it is enabled.
	_, err = tx.ExecContext(ctx, `INSERT INTO vm_activity_outbox(event_id,company,body) VALUES(?,?,?)`, event.ID, event.Company, data)
	return err
}

func (b *broker) finishRemoteAudit(ctx context.Context, id int64, started time.Time, result sshResult) error {
	duration := time.Since(started).Milliseconds()
	// Complete audit even when the request was canceled or reached its deadline.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
	defer cancel()
	tx, err := b.db.BeginTx(saveCtx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw []byte
	err = tx.QueryRowContext(saveCtx, `SELECT body FROM vm_exec_audit WHERE audit_id=? AND phase='start'`, id).Scan(&raw)
	if err == nil {
		var event vmActivity
		if err := json.Unmarshal(raw, &event); err != nil {
			return err
		}
		event.ID, event.Phase, event.Ended, event.ExitCode = randomSecret(), "finish", time.Now().UTC().Format(time.RFC3339Nano), result.ExitCode
		if err := b.appendVMExec(saveCtx, tx, id, event); err != nil {
			return err
		}
	} else if err != sql.ErrNoRows {
		return err
	}
	if _, err := tx.ExecContext(saveCtx, `UPDATE ssh_audit SET exit_code=?,duration_ms=?,output_bytes=?,error=? WHERE id=?`, result.ExitCode, duration, result.Bytes, result.Problem, id); err != nil {
		return err
	}
	return tx.Commit()
}
