package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/fsx"
	"megamind/node/internal/paths"
	"megamind/node/internal/presence"
	"megamind/node/internal/workview"
)

const approveUsage = `usage: mm approve [--company SLUG]             what waits for you, to say yes or no there
       mm approve ID [--no] [--company SLUG]   say yes with your fingerprint, or no
       mm approve setup [--company SLUG]       let this Mac approve (once for each company)`

// approver says yes or no in the terminal. A yes is signed by the Mac's security
// chip after the person's fingerprint or password (internal/presence).
type approver struct {
	client  *api.Client
	account string
	layout  paths.Layout
	company engine.CompanyView
	sign    func(ctx context.Context, dir string, key presence.Key, reason string, message []byte) (string, error)
}

func newApprover(c *api.Client, layout paths.Layout, company engine.CompanyView) (*approver, error) {
	var st engine.StatusView
	if err := c.Do(context.Background(), http.MethodGet, "/v1/status", nil, &st); err != nil {
		return nil, err
	}
	if st.Account == nil {
		return nil, errors.New("sign in first: mm login")
	}
	return &approver{c, st.Account.ID, layout, company, presence.Sign}, nil
}

func (a *approver) path(rest string) string {
	return "/v1/companies/" + url.PathEscape(a.company.Slug) + rest
}

func (a *approver) keyFile() string { return filepath.Join(a.layout.State, "approval-key.json") }

func (a *approver) key() (key presence.Key) {
	if raw, err := os.ReadFile(a.keyFile()); err == nil {
		_ = json.Unmarshal(raw, &key)
	}
	return key
}

func (a *approver) overview(ctx context.Context) (all workview.Overview, err error) {
	err = a.client.Do(ctx, http.MethodGet, a.path("/work"), nil, &all)
	return all, err
}

// keyCode is what this terminal and the browser both show of a key.
func keyCode(key presence.Key) string {
	if key.Public == "" {
		return ""
	}
	sum := strings.ToUpper(fmt.Sprintf("%x", sha256.Sum256([]byte(key.Public))))
	return sum[:4] + "-" + sum[4:8] + "-" + sum[8:12]
}

var errNoApprovalKey = errors.New("this computer may not approve yet: run mm approve setup")

// decide gives the person's answer to one request as they saw it.
func (a *approver) decide(ctx context.Context, all workview.Overview, w workview.Approval, yes bool) error {
	in := map[string]any{"digest": w.Digest, "approve": yes}
	if yes {
		key := a.key()
		if key.Blob == "" || keyCode(key) != all.ApprovalKey {
			return errNoApprovalKey
		}
		message := "megamind approval v1\n" + a.company.Slug + "\n" + all.Device + "\n" + w.ID + "\n" + w.Digest
		what := w.Command
		if w.Act != "" {
			what = "hive " + w.Act + " · " + w.Project + " · " + w.Branch + " · " + what
		}
		sig, err := a.sign(ctx, a.layout.State, key, "approve for "+a.company.Name+": "+shortLine(what, 150), []byte(message))
		if err != nil {
			return err
		}
		in["signature"] = sig
	}
	return a.client.DoForAccount(ctx, a.account, http.MethodPost, a.path("/approvals/"+url.PathEscape(w.ID)), in, nil)
}

// setup makes the key of this Mac and has the person let it in, in the browser
// where they are signed in: an Agent could make a key too, but not that click.
func (a *approver) setup(ctx context.Context, out io.Writer, open func(string) error) error {
	key := a.key()
	if key.Blob == "" {
		var err error
		if key, err = presence.Create(ctx, a.layout.State); err != nil {
			return err
		}
		raw, err := json.Marshal(key)
		if err != nil {
			return err
		}
		if err := fsx.WriteFile(a.keyFile(), raw); err != nil {
			return err
		}
	}
	all, err := a.overview(ctx)
	if err != nil {
		return err
	}
	if all.ApprovalKey != keyCode(key) {
		page := a.company.Origin + "/companies/" + url.PathEscape(a.company.Slug) + "/teams?" + url.Values{"device": {all.Device}, "key": {key.Public}}.Encode()
		fmt.Fprintf(out, "Opening the browser once, to let this Mac approve in %s.\nIt must show this code: %s\n\n  %s\n\nWaiting…\n", a.company.Name, keyCode(key), page)
		_ = open(page)
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		for all.ApprovalKey != keyCode(key) {
			select {
			case <-ctx.Done():
				return errors.New("nobody confirmed it in the browser: run mm approve setup again")
			case <-time.After(2 * time.Second):
			}
			if next, err := a.overview(ctx); err == nil {
				all = next
			}
		}
	}
	fmt.Fprintf(out, "This Mac approves in %s now, each time with your fingerprint or password.\n", a.company.Name)
	return nil
}

func runApprove(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("approve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	company, no := fs.String("company", "", ""), fs.Bool("no", false, "")
	what := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		what, args = args[0], args[1:]
	}
	if fs.Parse(args) != nil || fs.NArg() > 0 || *no && (what == "" || what == "setup") {
		return errors.New(approveUsage)
	}
	c, companies, at, err := workCompanies(layout, *company)
	if err != nil {
		return err
	}
	a, err := newApprover(c, layout, companies[at])
	if err != nil {
		return err
	}
	ctx := context.Background()
	if what == "setup" {
		return a.setup(ctx, out, engine.OpenBrowser)
	}
	all, err := a.overview(ctx)
	if err != nil {
		return err
	}
	terminal, _ := out.(*os.File)
	width, _, screen := termSize(terminal)
	if screen && what == "" {
		// Where nothing waits here, look in the other companies, unless one was named.
		for next := 1; len(all.Approvals) == 0 && *company == "" && next < len(companies); next++ {
			i := (at + next) % len(companies)
			a.company = companies[i]
			if other, err := a.overview(ctx); err == nil && len(other.Approvals) > 0 {
				at, all = i, other
			}
		}
		if a.company = companies[at]; len(all.Approvals) > 0 {
			view, door := newWork(layout, c, companies, at)
			view.Ask(all)
			if shown, err := workShown(view, door, terminal); shown {
				return err
			}
		}
	}
	for _, w := range all.Approvals {
		if what != "" && w.ID != what {
			continue
		}
		fmt.Fprintln(out, workview.ApprovalText(w, width))
		if what == "" {
			fmt.Fprintf(out, "Yes: mm approve %s --company %s\nNo:  mm approve %[1]s --no --company %[2]s\n\n", w.ID, a.company.Slug)
			continue
		}
		if err := a.decide(ctx, all, w, !*no); err != nil {
			return approveError(err)
		}
		fmt.Fprintln(out, approvalResult(w, !*no))
		return nil
	}
	if what != "" {
		return errors.New("nothing with this id waits for you: it was decided, corrected or expired")
	}
	if len(all.Approvals) == 0 && screen && *company == "" {
		fmt.Fprintln(out, "Nothing waits for you.")
	} else if len(all.Approvals) == 0 {
		fmt.Fprintf(out, "Nothing waits for you in %s.\n", a.company.Name)
	}
	return nil
}

func approvalResult(w workview.Approval, yes bool) string {
	if !yes {
		return "Declined. It will not run."
	}
	if w.Act == "rule" {
		return "Approved. This check applies to future landings."
	}
	return "Approved. It runs once, now."
}

// approveError says what to do where the chip cannot help.
func approveError(err error) error {
	switch {
	case errors.Is(err, presence.ErrRefused):
		return errors.New("not approved: you did not confirm")
	case errors.Is(err, presence.ErrUnavailable):
		return errors.New("this computer cannot ask for your fingerprint: approve in the browser, on the Teams page of the company")
	}
	return err
}
