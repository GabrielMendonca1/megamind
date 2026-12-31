package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/presence"
	"megamind/node/internal/workview"
)

// runWork shows who works on what. In a terminal it is a page of the app;
// elsewhere it prints once.
func runWork(layout paths.Layout, args []string, out io.Writer) error {
	fs, task := flag.NewFlagSet("work", flag.ContinueOnError), ""
	fs.SetOutput(io.Discard)
	company, asJSON, network := fs.String("company", "", ""), fs.Bool("json", false, ""), fs.Bool("network", false, "")
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		task, args = args[0], args[1:]
	}
	if fs.Parse(args) != nil || fs.NArg() > 0 || *network && task != "" {
		return errors.New("usage: mm work [TASK | --network] [--company SLUG] [--json]")
	}
	to := workview.AtTask(task)
	if *network {
		to = workview.AtNetwork()
	}
	if !*asJSON {
		if shown, err := runApp(layout, *company, to, out); shown {
			return err
		}
	}
	return printWork(layout, *company, to, *asJSON, task, out)
}

// printWork is a page once, where there is no screen for it.
func printWork(layout paths.Layout, slug string, page workview.Open, asJSON bool, task string, out io.Writer) error {
	_, companies, at, err := workCompanies(layout, slug)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if !asJSON {
		text, err := workview.Print(ctx, newCompany(layout, "", companies[at]), page, 100)
		if err == nil {
			_, err = io.WriteString(out, text)
		}
		return err
	}
	raw, err := askWork(ctx, layout, companies[at].Slug, task)
	if err == nil && page.Tab == "Hive" {
		var all struct{ Hive json.RawMessage }
		err = json.Unmarshal(raw, &all)
		raw = all.Hive
	}
	if err != nil {
		return err
	}
	return writeJSON(out, raw)
}

// askWork is GET /person/work as the server said it. It looks for mm each time: it may have started again.
func askWork(ctx context.Context, layout paths.Layout, slug, task string) (raw json.RawMessage, err error) {
	c, err := api.Dial(layout)
	if err == nil {
		path := strings.TrimSuffix("/v1/companies/"+url.PathEscape(slug)+"/work?"+url.Values{"task": {task}}.Encode(), "?task=")
		err = c.Do(ctx, http.MethodGet, path, nil, &raw)
	}
	return raw, workTrouble(err, slug)
}

// newCompany is how the pages ask the server of a company, and answer it for the person. The account is the one of when
// the person began: mm may switch while they type.
func newCompany(layout paths.Layout, account string, company engine.CompanyView) *workview.Company {
	reach := func() (*approver, error) {
		c, err := api.Dial(layout)
		if err != nil {
			return nil, workTrouble(err, "")
		}
		return &approver{c, account, layout, company, presence.Sign}, nil
	}
	return &workview.Company{
		Slug: company.Slug,
		Key:  func() string { return keyCode((&approver{layout: layout}).key()) },
		V2:   slices.Contains(company.Features, "hive_v2"),
		Get: func(ctx context.Context, task string, into any) error {
			if company.Slug == "" {
				_, _, _, err := workCompanies(layout, "")
				return cmp.Or(err, errNoCompany) // the App opens the pages of a company that is there now
			}
			raw, err := askWork(ctx, layout, company.Slug, task)
			if err == nil && json.Unmarshal(raw, into) != nil {
				err = workview.Trouble{What: "The server sent something this mm cannot read.", Do: "Run mm update."}
			}
			return err
		},
		Decide: func(ctx context.Context, all workview.Overview, w workview.Approval, yes bool) (string, error) {
			a, err := reach()
			if err == nil {
				err = a.decide(ctx, all, w, yes)
			}
			return approvalResult(w, yes), approveError(err)
		},
		Tell: func(ctx context.Context, body map[string]any) error {
			a, err := reach()
			if err == nil {
				err = postHive(ctx, a.client, account, company, body)
			}
			return err
		},
	}
}

var errNoCompany error = workview.Trouble{What: "This computer is in no company yet.", Do: "Sign in under Accounts, or run mm login."}

// workCompanies are the companies of this computer and the one meant: slug, or
// that of this folder, or the first.
func workCompanies(layout paths.Layout, slug string) (c *api.Client, out []engine.CompanyView, at int, err error) {
	if c, err = api.Dial(layout); err != nil {
		return nil, nil, 0, workTrouble(err, "")
	}
	var all []engine.CompanyView
	if err := c.Do(context.Background(), http.MethodGet, "/v1/companies", nil, &all); err != nil {
		return nil, nil, 0, workTrouble(err, "mm")
	}
	here, _ := os.Getwd()
	folder, found := "", slug == ""
	for _, x := range all {
		if !x.Enrolled {
			continue
		}
		out = append(out, x)
		if x.Slug == slug {
			at, found = len(out)-1, true
		}
		for _, dir := range x.Projects {
			if rel, err := filepath.Rel(dir, here); slug == "" && err == nil && filepath.IsLocal(rel) && len(dir) > len(folder) {
				folder, at = dir, len(out)-1
			}
		}
	}
	switch {
	case len(out) == 0:
		err = errNoCompany
	case !found:
		err = fmt.Errorf("%s is not a company of this computer", slug)
	}
	return c, out, at, err
}

// workTrouble says in plain words what happened, and the one thing to do.
func workTrouble(err error, company string) error {
	e, server := &api.Error{}, "The server of "+company
	if err == nil || errors.Is(err, context.Canceled) {
		return err
	}
	answered := errors.As(err, &e)
	for _, t := range []struct {
		is       bool
		what, do string
	}{
		{errors.Is(err, context.DeadlineExceeded) || e.Code == "hub_unavailable", server + " does not answer.", "Check your network. mm goes on trying."},
		{!answered, "mm is not running on this computer.", "Open the Megamind app or run mm daemon."},
		{e.Code == "unsupported_feature", server + " is too old to show the work.", "Ask its owner to update it."},
		{e.Code == "not_enrolled" || e.Status == 401 || e.Code == "sign_in_required", "You are not signed in to " + company + " any more.", "Sign in again under Accounts, or run mm login."},
		{e.Code == "vault_unavailable", "mm cannot reach your login: the keychain is locked.", "Unlock this computer. mm goes on trying."},
		{e.Status == 403, "You may not see this work in " + company + ".", "Ask its owner."},
		{e.Status == 404 && e.Code != "", "This task is not in " + company + ", or you may not see it.", "Go back and choose another one."},
		{e.Status == 404, "The mm that runs here is older than this one.", "Restart the Megamind app or mm daemon."},
		{true, server + " has a problem.", "Wait a moment: mm goes on trying. If it stays, tell its owner."},
	} {
		if t.is {
			return workview.Trouble{What: t.what, Do: t.do}
		}
	}
	return err
}
