// Package channels keeps what the person lets their Agent read on this computer.
package channels

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"megamind/node/internal/agentfiles"
	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
)

// Client belongs to one account on this computer. Project keys alone are not
// unique, even among the companies of one person.
type Client struct {
	Layout   paths.Layout
	Account  string
	Projects []Project
	Browser  func(string) error
	google   http.RoundTripper // tests only
}

type Project struct {
	Server  string `json:"server"`
	Person  string `json:"person"`
	Company string `json:"company"`
	Key     string `json:"key"`
}

type chat struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type grant struct {
	Project Project  `json:"project"`
	Chat    chat     `json:"chat"`
	Key     string   `json:"key,omitempty"`
	Issued  []string `json:"issued,omitempty"`
}

const Usage = `mm channels
mm channels connect whatsapp
mm channels connect gmail --client FILE
mm channels allow CHANNEL CHAT --project KEY [--company SLUG]
mm channels deny CHANNEL CHAT
mm channels disconnect CHANNEL

CHANNEL is whatsapp or gmail. Give the exact name or ID of a chat or Gmail label.`

var errUsage = errors.New("usage: " + Usage)

// Command is for the terminal only. No Agent tool can change a grant.
func (c Client) Command(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		wa := c.whatsapp(ctx, "list", "", Project{}, out)
		gm := c.gmail(ctx, "list", "", Project{}, out)
		return errors.Join(wa, gm)
	}
	if len(args) < 2 {
		return errUsage
	}
	run := c.whatsapp
	switch args[1] {
	case "gmail":
		if args[0] == "connect" {
			if len(args) != 4 || args[2] != "--client" || args[3] == "" {
				return errUsage
			}
			return c.gmail(ctx, "connect", args[3], Project{}, out)
		}
		run = c.gmail
	case "whatsapp":
	default:
		return errUsage
	}
	switch args[0] {
	case "connect", "disconnect":
		if len(args) == 2 {
			return run(ctx, args[0], "", Project{}, out)
		}
	case "deny":
		if len(args) == 3 && args[2] != "" {
			return run(ctx, "deny", args[2], Project{}, out)
		}
	case "allow":
		company := ""
		if len(args) == 7 && args[5] == "--company" && agentfiles.ValidSlug(args[6]) {
			company, args = args[6], args[:5]
		}
		if len(args) == 5 && args[2] != "" && args[3] == "--project" && remote.ProjectID.MatchString(args[4]) {
			p, err := c.project(args[4], company)
			if err != nil {
				return err
			}
			return run(ctx, "allow", args[2], p, out)
		}
	}
	return errUsage
}

func (c Client) project(key, company string) (Project, error) {
	if c.Account == "" && company == "" { // local only; no signed-in account inherits it
		return Project{Key: key}, nil
	}
	var match Project
	for _, p := range c.Projects {
		if p.Key == key && (company == "" || p.Company == company) {
			if match.Key != "" {
				return Project{}, errors.New("more than one company has this project: add --company SLUG")
			}
			match = p
		}
	}
	if match.Key == "" {
		return Project{}, errors.New("no such project here: use mm map to choose its folder first")
	}
	return match, nil
}

const lockWait = 5 * time.Second

func (c Client) lock() (string, *fsx.Lock, error) { return c.lockWithin(lockWait) }

// Hold the lock until the last child exits. Neither a late sync nor a late
// change of permissions can bring a disconnected channel back.
func (c Client) lockWithin(wait time.Duration) (dir string, lock *fsx.Lock, err error) {
	account := c.Account
	if account == "" {
		account = "local"
	} else if !agentfiles.AccountID.MatchString(account) {
		return "", nil, errors.New("unknown account: run mm login")
	}
	root := filepath.Join(c.Layout.State, "channels")
	dir = filepath.Join(root, account)
	for _, path := range []string{c.Layout.Root, c.Layout.State, root, dir} {
		if err := fsx.ProtectDir(path); err != nil {
			return "", nil, err
		}
	}
	for end := time.Now().Add(wait); ; time.Sleep(50 * time.Millisecond) { // the Agent may be reading
		if lock, err = fsx.TryLock(filepath.Join(dir, "lock")); !errors.Is(err, fsx.ErrLocked) || !time.Now().Before(end) {
			break
		}
	}
	if errors.Is(err, fsx.ErrLocked) {
		err = errors.New("mm is using your channels: try again in a moment")
	}
	return dir, lock, err
}

// The file exists only after the channel has connected. An empty list gives
// no access. To revoke a chat we need neither the program nor the network.
func grants(dir string) ([]grant, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fsx.ErrUnsafe
	}
	file := filepath.Join(dir, "allowed.json")
	info, err = os.Lstat(file)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fsx.ErrUnsafe
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var all []grant
	if json.Unmarshal(raw, &all) != nil || all == nil {
		return nil, errors.New("mm cannot read the channel permissions: disconnect and connect again")
	}
	return all, nil
}

func save(dir string, all []grant) error {
	raw, err := json.Marshal(all)
	if err != nil {
		return err
	}
	return fsx.WriteFile(filepath.Join(dir, "allowed.json"), raw)
}

func (p Project) label() string {
	if p.Company == "" {
		return p.Key + " (local only)"
	}
	return p.Company + "/" + p.Key
}

func allow(dir string, all []grant, p Project, chosen chat, out io.Writer) error {
	i := slices.IndexFunc(all, func(g grant) bool { return g.Project == p && g.Chat.ID == chosen.ID })
	if i < 0 {
		all = append(all, grant{Project: p, Chat: chosen, Key: rand.Text()})
	} else {
		all[i].Chat = chosen // keep this grant's references on a repeated allow
	}
	if err := save(dir, all); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s may read %q (%s).\n", p.label(), chosen.Name, chosen.ID)
	return nil
}

func deny(dir string, all []grant, which, kind string, out io.Writer) error {
	var chats []chat
	for _, g := range all {
		chats = append(chats, g.Chat)
	}
	chosen, err := findChat(chats, which, kind)
	if err != nil {
		return err
	}
	if err := save(dir, slices.DeleteFunc(all, func(g grant) bool { return g.Chat.ID == chosen.ID })); err != nil {
		return err
	}
	fmt.Fprintf(out, "No project may read that %s now.\n", kind)
	return nil
}

// Names are for the person, never for the command line of another program.
func findChat(chats []chat, which, kind string) (chat, error) {
	var found chat
	for _, ch := range chats {
		if ch.ID != which && (ch.Name != which || kind == "chat" && strings.Contains(which, "@")) {
			continue
		}
		if found.ID != "" && found.ID != ch.ID {
			return chat{}, fmt.Errorf("more than one %s has this name: use its ID", kind)
		}
		found = ch
	}
	if found.ID == "" {
		return chat{}, fmt.Errorf("no such %s: use its exact name or ID", kind)
	}
	return found, nil
}

func listGrants(out io.Writer, name, kind string, all []grant) {
	fmt.Fprintf(out, "%s: connected.\n", name)
	if len(all) == 0 {
		fmt.Fprintf(out, "  No project may read any %s.\n", kind)
	}
	for _, g := range all {
		fmt.Fprintf(out, "  %s: %q (%s)\n", g.Project.label(), g.Chat.Name, g.Chat.ID)
	}
}
