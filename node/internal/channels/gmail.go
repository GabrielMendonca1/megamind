package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

func (c Client) gmail(ctx context.Context, action, which string, p Project, out io.Writer) error {
	root, lock, err := c.lock()
	if err != nil {
		return err
	}
	defer lock.Unlock()
	dir := filepath.Join(root, "gmail")
	var all []grant
	if action != "connect" && action != "disconnect" {
		all, err = grants(dir)
		if errors.Is(err, os.ErrNotExist) {
			if action == "list" {
				fmt.Fprintln(out, "Gmail: not connected.")
				return nil
			}
			return errors.New("Gmail is not connected: run mm channels connect gmail --client FILE")
		}
		if err != nil {
			return err
		}
		if action == "deny" {
			return deny(dir, all, which, "label", out)
		}
	}
	g, err := c.openGmail(dir)
	if err != nil {
		return err
	}
	if action == "disconnect" {
		if err := g.forget(nil); err != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return errors.New("mm could not remove the Gmail files: disconnect again")
		}
		fmt.Fprintln(out, "Gmail disconnected. Its login and label permissions are gone.")
		return nil
	}
	if action == "connect" {
		return g.connect(ctx, dir, which, c.Browser, out)
	}
	if err := g.load(); err != nil {
		return err
	}
	box, err := g.list(ctx, "", "", 0)
	if err != nil {
		return err
	}
	if action == "allow" {
		chosen, err := findChat(box.labels, which, "label")
		if err != nil {
			return err
		}
		return allow(dir, all, p, chosen, out)
	}
	listGrants(out, "Gmail", "label", all)
	return nil
}

type gmail struct {
	client *http.Client
	vault  vault.Vault
	login  gmailLogin
}

// Use mm's vault with a namespace of this channel's own. It is the channel
// lock, not the daemon lock, that serializes its writes, also in the file
// vault. Each call opens it afresh: a disconnect invalidates every reader.
func (c Client) openGmail(dir string) (*gmail, error) {
	layout := paths.New(dir)
	for _, path := range []string{layout.Root, layout.State} {
		if err := fsx.ProtectDir(path); err != nil {
			return nil, err
		}
	}
	v, err := vault.Open(layout)
	if err != nil {
		return nil, errGmailVault
	}
	client := remote.NewHTTPClient() // no redirects, even on the token request
	client.Timeout = 15 * time.Second
	if c.google != nil {
		client.Transport = c.google
	}
	return &gmail{client: client, vault: v}, nil
}

const gmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me/"

var (
	googleID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	errLargeMail = errors.New("this message is too large")
	errGone      = errors.New("this Gmail item no longer exists")
)

// get can renew an expired access token once. An error never repeats a URL,
// a Google diagnostic, an address or part of a mail.
func (g *gmail) get(ctx context.Context, path string, query url.Values, out any) error {
	renew := g.login.Access == "" || time.Until(g.login.Expires) < time.Minute
	for {
		if renew {
			if err := g.renew(ctx); err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, gmailAPI+path+"?"+query.Encode(), nil)
		if err != nil {
			return errGoogle
		}
		req.Header.Set("Authorization", "Bearer "+g.login.Access)
		resp, err := g.client.Do(req)
		if err != nil {
			return errGoogle
		}
		if resp.StatusCode == http.StatusUnauthorized {
			resp.Body.Close()
			if renew {
				return g.forget(errRevoked)
			}
			renew = true
			continue
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNotFound:
			return errGone
		case http.StatusForbidden:
			return errors.New("Google refused access to Gmail: check the app's access and connect Gmail again")
		case http.StatusOK:
		default:
			return errGoogle
		}
		const maxBytes = 4 << 20
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		if err != nil {
			return errGoogle
		}
		if len(raw) > maxBytes {
			return errLargeMail
		}
		if json.Unmarshal(raw, out) != nil {
			return errGoogle
		}
		return nil
	}
}

type mailbox struct {
	labels   []chat
	messages []mail
}

// Without a label ask for label names only. With one, ask for individual
// messages, never a thread: other messages in it may not have this label.
func (g *gmail) list(ctx context.Context, label, search string, limit int) (mailbox, error) {
	var box mailbox
	path, q := "labels", url.Values{}
	if label != "" {
		if !googleID.MatchString(label) || limit < 1 || limit > 20 || len(search) > 1024 {
			return box, errors.New("invalid Gmail request")
		}
		path = "messages"
		q.Set("labelIds", label)
		q.Set("maxResults", strconv.Itoa(limit))
		if search != "" {
			q.Set("q", search)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	seen := map[string]bool{}
	for range 10 {
		var page struct {
			Labels   []chat                `json:"labels"`
			Messages []struct{ ID string } `json:"messages"`
			Next     string                `json:"nextPageToken"`
		}
		if err := g.get(ctx, path, q, &page); err != nil {
			return mailbox{}, err
		}
		if label == "" {
			for _, l := range page.Labels {
				if len(box.labels) >= 10000 {
					return mailbox{}, errGoogle
				}
				if googleID.MatchString(l.ID) && l.Name != "" && len(l.Name) <= 1024 {
					box.labels = append(box.labels, l)
				}
			}
		} else {
			for _, item := range page.Messages {
				if !googleID.MatchString(item.ID) || seen[item.ID] {
					continue
				}
				seen[item.ID] = true
				m, err := g.message(ctx, label, item.ID)
				if err != nil && !errors.Is(err, errGone) {
					return mailbox{}, err
				}
				if err == nil {
					box.messages = append(box.messages, m)
				}
				if len(box.messages) == limit || len(seen) >= 40 {
					return box, nil
				}
			}
		}
		if page.Next == "" {
			return box, nil
		}
		if len(page.Next) > 4096 || page.Next == q.Get("pageToken") {
			return mailbox{}, errGoogle
		}
		q.Set("pageToken", page.Next)
	}
	if label == "" {
		return mailbox{}, errGoogle // never resolve a name from a partial list
	}
	return box, nil
}
