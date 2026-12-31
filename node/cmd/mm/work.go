package main

import (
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
	c, companies, at, err := workCompanies(layout, *company)
	if err != nil {
		return err
	}
	to := workview.AtTask(task)
	if *network {
		to = workview.AtNetwork()
	}
	if shown, err := runApp(layout, c, companies, at, to, *asJSON, out); shown {
		return err
	}
	ctx, shared := context.Background(), newCompany(layout, c, companies[at])
	if *asJSON {
		raw, err := askWork(ctx, layout, c, companies[at].Slug, task)
		if err != nil {
			return err
		}
		return writeJSON(out, raw)
	}
	text, err := workview.Print(ctx, shared, to, 100)
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, text)
	return err
}

// askWork is GET /person/work as the server said it.
func askWork(ctx context.Context, layout paths.Layout, c *api.Client, slug, task string) (raw json.RawMessage, err error) {
	path := strings.TrimSuffix("/v1/companies/"+url.PathEscape(slug)+"/work?"+url.Values{"task": {task}}.Encode(), "?task=")
	err = c.Do(ctx, http.MethodGet, path, nil, &raw)
	var e *api.Error
	if err != nil && ctx.Err() == nil && (!errors.As(err, &e) || e.Status == http.StatusUnauthorized) { // mm may have started again, at another address
		if again, dialed := api.Dial(layout); dialed == nil {
			err = again.Do(ctx, http.MethodGet, path, nil, &raw)
		}
	}
	return raw, workTrouble(err, slug)
}

// newCompany is how the pages ask the server of a company, and answer it for the person.
func newCompany(layout paths.Layout, c *api.Client, company engine.CompanyView) *workview.Company {
	return &workview.Company{
		Signer: keyCode((&approver{layout: layout}).key()),
		V2:     slices.Contains(company.Features, "hive_v2"),
		Get: func(ctx context.Context, task string, into any) error {
			raw, err := askWork(ctx, layout, c, company.Slug, task)
			if err == nil && json.Unmarshal(raw, into) != nil {
				err = workview.Trouble{What: "The server sent something this mm cannot read.", Do: "Run mm update."}
			}
			return err
		},
		Decide: func(ctx context.Context, all workview.Overview, w workview.Approval, yes bool) (string, error) {
			a, err := dialApprover(layout, company)
			if err == nil {
				err = a.decide(ctx, all, w, yes)
			}
			return approvalResult(w, yes), approveError(err)
		},
		Tell: func(ctx context.Context, body map[string]any) error {
			a, err := dialApprover(layout, company)
			if err != nil {
				return err
			}
			return postHive(ctx, a.client, a.account, company, body)
		},
	}
}

// dialApprover reaches mm again: it may have started again since the screen opened.
func dialApprover(layout paths.Layout, company engine.CompanyView) (*approver, error) {
	c, err := api.Dial(layout)
	if err != nil {
		return nil, workTrouble(err, "")
	}
	return newApprover(c, layout, company)
}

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
		err = workview.Trouble{What: "This computer is in no company yet.", Do: "Run mm login."}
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
		{errors.Is(err, context.DeadlineExceeded) || e.Code == "hub_unavailable", server + " does not answer.", "Check your network. mm work goes on trying."},
		{!answered, "mm is not running on this computer.", "Open the Megamind app or run mm daemon."},
		{e.Code == "unsupported_feature", server + " is too old to show the work.", "Ask its owner to update it."},
		{e.Code == "not_enrolled" || e.Status == 401 || e.Code == "sign_in_required", "You are not signed in to " + company + " any more.", "Run mm login."},
		{e.Code == "vault_unavailable", "mm cannot reach your login: the keychain is locked.", "Unlock this computer. mm work goes on trying."},
		{e.Status == 403, "You may not see this work in " + company + ".", "Ask its owner."},
		{e.Status == 404 && e.Code != "", "This task is not in " + company + ", or you may not see it.", "Go back and choose another one."},
		{e.Status == 404, "The mm that runs here is older than this one.", "Restart the Megamind app or mm daemon."},
		{true, server + " has a problem.", "Wait a moment: mm work goes on trying. If it stays, tell its owner."},
	} {
		if t.is {
			return workview.Trouble{What: t.what, Do: t.do}
		}
	}
	return err
}
