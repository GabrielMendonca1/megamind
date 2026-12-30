package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"megamind/node/internal/fsx"
)

var (
	errInstall = errors.New("wacli is missing: install wacli and try again")
	errUpdate  = errors.New("this wacli is too old: update wacli and try again")
	errBusy    = errors.New("the WhatsApp store is locked: close the other wacli and try again")
	errLogin   = errors.New("WhatsApp signed out: run mm channels disconnect whatsapp, then mm channels connect whatsapp")
	errConnect = errors.New("WhatsApp is not connected: run mm channels connect whatsapp")
)

func (c Client) whatsapp(ctx context.Context, action, which string, p Project, out io.Writer) error {
	root, lock, err := c.lock()
	if err != nil {
		return err
	}
	defer lock.Unlock()
	dir := filepath.Join(root, "whatsapp")
	if action == "disconnect" {
		if err := os.RemoveAll(dir); err != nil {
			return errors.New("mm could not remove the WhatsApp copy: close wacli and disconnect again")
		}
		fmt.Fprintln(out, "WhatsApp disconnected. Its login and local copy are gone.")
		return nil
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		switch action {
		case "list":
			fmt.Fprintln(out, "WhatsApp: not connected.")
			return nil
		case "connect":
			return connectWA(ctx, dir, out)
		default:
			return errConnect
		}
	} else if err != nil {
		return err
	}
	if err := fsx.ProtectDir(dir); err != nil {
		return err
	}
	all, err := grants(dir)
	if errors.Is(err, os.ErrNotExist) {
		return errLogin // a sign-in was interrupted; never mix two logins in one store
	}
	if err != nil {
		return err
	}
	if action == "deny" {
		return deny(dir, all, which, "chat", out)
	}
	wa := whatsapp{dir}
	if err := wa.status(ctx); err != nil {
		return err
	}
	if action == "allow" {
		chats, err := wa.chats(ctx)
		if err != nil {
			return err
		}
		chosen, err := findChat(chats, which, "chat")
		if err != nil {
			return err
		}
		return allow(dir, all, p, chosen, out)
	}
	listGrants(out, "WhatsApp", "chat", all)
	return nil
}

func connectWA(ctx context.Context, dir string, out io.Writer) (err error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if remove := os.RemoveAll(dir); remove != nil {
				err = errors.New("WhatsApp did not connect: run mm channels disconnect whatsapp to remove the unfinished login")
			}
		}
	}()
	wa := whatsapp{dir}
	if err := wa.run(ctx, out, nil, "auth", "--idle-exit", "5s"); err != nil {
		return err
	}
	if err := wa.status(ctx); err != nil {
		return err
	}
	if err := save(dir, []grant{}); err != nil {
		return err
	}
	fmt.Fprintln(out, "WhatsApp connected. No project may read any chat yet.")
	return nil
}

type whatsapp struct{ dir string }

func (w whatsapp) status(ctx context.Context) error {
	var result struct {
		Authenticated *bool `json:"authenticated"`
	}
	if err := w.run(ctx, nil, &result, "auth", "status"); err != nil {
		return err
	}
	if result.Authenticated == nil {
		return errUpdate
	}
	if !*result.Authenticated {
		return errLogin
	}
	return nil
}

// A chat is named by its full WhatsApp ID, not by a number, a prefix or a
// display name that another chat could take tomorrow.
var jid = regexp.MustCompile(`^[0-9]{1,32}(-[0-9]{1,32})?@(s\.whatsapp\.net|g\.us|lid|newsletter)$`)

func (w whatsapp) chats(ctx context.Context) ([]chat, error) {
	if err := w.sync(ctx); err != nil {
		return nil, err
	}
	var list []struct{ JID, Name string }
	if err := w.run(ctx, nil, &list, "chats", "list", "--limit", "10000"); err != nil {
		return nil, err
	}
	var chats []chat
	for _, ch := range list {
		if jid.MatchString(ch.JID) && len(ch.Name) <= 1024 {
			chats = append(chats, chat{ch.JID, ch.Name})
		}
	}
	return chats, nil
}

// sync brings every chat up to date: what follows only reads the local copy.
func (w whatsapp) sync(ctx context.Context) error {
	if err := w.status(ctx); err != nil {
		return err
	}
	return w.run(ctx, nil, nil, "sync", "--once", "--idle-exit", "3s")
}

// wacli passes searches to SQLite FTS5. Send one literal phrase, not an
// expression: punctuation is ordinary text and a doubled quote is a quote.
func waPhrase(text string) string {
	return `"` + strings.ReplaceAll(text, `"`, `""`) + `"`
}

// Use the granted JID both as a filter and to verify each row. Ignore the
// provider's counts, snippets, chat names and any rows from other chats.
func (w whatsapp) messages(ctx context.Context, id, query string, limit int) ([]mail, error) {
	if !jid.MatchString(id) {
		return nil, errRead
	}
	args := []string{"messages", "list", "--chat", id, "--limit", strconv.Itoa(limit)}
	if query != "" {
		args[1] = "search"
		args = append(args, "--", waPhrase(query)) // no search text can become a flag
	}
	var result struct {
		Messages []struct{ ChatJID, MsgID, SenderJID, Timestamp, Text, DisplayText string }
	}
	if err := w.run(ctx, nil, &result, args...); err != nil {
		return nil, err
	}
	var out []mail
	same := map[string]bool{id: true}
	for _, m := range result.Messages {
		if _, asked := same[m.ChatJID]; !asked {
			same[m.ChatJID] = w.sameChat(ctx, id, m.ChatJID)
		}
		if !same[m.ChatJID] || m.MsgID == "" || len(m.MsgID) > 256 {
			continue
		}
		text := m.Text
		if text == "" {
			text = m.DisplayText
		}
		out = append(out, mail{ID: m.MsgID, From: m.SenderJID, Date: m.Timestamp, Text: text})
		if len(out) == limit {
			break
		}
	}
	return out, nil
}

// sameChat: a person has a phone's JID and a hidden one (@lid). Newer wacli
// moves chats from the hidden one to the phone's, and answers for either with
// rows of both. Only wacli knows who is who, so ask it: a row of any other
// chat stays out.
func (w whatsapp) sameChat(ctx context.Context, a, b string) bool {
	if !strings.HasSuffix(a, "@lid") {
		a, b = b, a
	}
	if !strings.HasSuffix(a, "@lid") || !strings.HasSuffix(b, "@s.whatsapp.net") || !jid.MatchString(a) {
		return false
	}
	var shown struct{ JID string }
	return w.run(ctx, nil, &shown, "chats", "show", "--jid", a) == nil && shown.JID == b
}

// run takes only fixed commands from this file. Neither the calling project
// nor the person's usual wacli home is a place to look for files.
func (w whatsapp) run(ctx context.Context, qr io.Writer, result any, args ...string) error {
	store := filepath.Join(w.dir, "store")
	if err := fsx.ProtectDir(store); err != nil {
		return err
	}
	flags, limit := []string{"--store", store}, 45*time.Second
	if qr != nil {
		limit = 3 * time.Minute
	} else {
		flags = append(flags, "--json")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "wacli", append(flags, args...)...)
	cmd.Dir, cmd.WaitDelay = w.dir, time.Second
	cmd.Env = []string{"HOME=" + w.dir, "USERPROFILE=" + w.dir, "PATH=" + os.Getenv("PATH")}
	stdout, stderr := &waOutput{qr: qr}, &waOutput{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if qr != nil {
		cmd.Stderr = stdout // wacli prints the QR on stderr; one writer, in order
	}
	err := cmd.Run()
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return errInstall
	}
	if ctx.Err() != nil {
		return errors.New("WhatsApp did not finish: check your connection and try again")
	}
	if err != nil {
		return waTrouble(stderr.buf.String() + stdout.buf.String())
	}
	if qr != nil {
		return nil
	}
	var reply struct {
		Success *bool           `json:"success"`
		Data    json.RawMessage `json:"data"`
	}
	if json.Unmarshal(stdout.buf.Bytes(), &reply) != nil || reply.Success == nil {
		return errUpdate
	}
	if !*reply.Success {
		return waTrouble(stdout.buf.String())
	}
	if result != nil && json.Unmarshal(reply.Data, result) != nil {
		return errUpdate
	}
	return nil
}

// Errors from wacli can include phone numbers and messages. Never repeat one.
func waTrouble(raw string) error {
	s := strings.ToLower(raw)
	says := func(words ...string) bool {
		for _, word := range words {
			if strings.Contains(s, word) {
				return true
			}
		}
		return false
	}
	switch {
	case says("locked", "busy"):
		return errBusy
	case says("unknown command", "unknown flag", "not defined", "unsupported", "too old"):
		return errUpdate
	case says("not authenticated", "signed out", "logged out", "not logged in", "wacli auth"):
		return errLogin
	}
	return errors.New("wacli could not read WhatsApp: check your connection and try again")
}

// Show the QR while auth waits for the phone, not after it exits. Only the
// blocks and their colors reach the terminal, not arbitrary control sequences.
var qrLine = regexp.MustCompile(`^(?:[ █▄▀]|\x1b\[(?:0|30|37|40|47)m)+$`)

type waOutput struct {
	buf   bytes.Buffer
	qr    io.Writer
	shown int
}

func (b *waOutput) Write(p []byte) (int, error) {
	if len(p) > (4<<20)-b.buf.Len() {
		return 0, errors.New("too much output from wacli")
	}
	n, err := b.buf.Write(p)
	for b.qr != nil {
		line, _, ok := bytes.Cut(b.buf.Bytes()[b.shown:], []byte{'\n'})
		if !ok {
			break
		}
		b.shown += len(line) + 1
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if qrLine.Match(line) || bytes.Equal(line, []byte("Scan this QR code with WhatsApp (Linked Devices):")) {
			if _, err := fmt.Fprintf(b.qr, "%s\n", line); err != nil {
				return n, err
			}
		}
	}
	return n, err
}
