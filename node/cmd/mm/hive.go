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
	"slices"
	"strings"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/workview"
)

const hiveUsage = `usage: mm hive [--company SLUG] [--json]
       mm hive stop [--company SLUG]
       mm hive quiet [--off] [--company SLUG]
       mm hive connect
       mm hive projects on|off|status [--company SLUG]`

func runHive(layout paths.Layout, args []string, out io.Writer) error {
	if len(args) == 1 {
		switch args[0] {
		case "connect":
			return channelCommand(layout, nil, out, true)
		case "--help", "-h":
			fmt.Fprintln(out, hiveUsage)
			return nil
		}
	}
	fs := flag.NewFlagSet("hive", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	company := fs.String("company", "", "")
	what, mode := "", ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		what, args = args[0], args[1:]
	}
	var asJSON, off bool
	switch what {
	case "":
		fs.BoolVar(&asJSON, "json", false, "")
	case "quiet":
		fs.BoolVar(&off, "off", false, "")
	case "stop":
	case "projects":
		if len(args) == 0 || !slices.Contains([]string{"on", "off", "status"}, args[0]) {
			return errors.New(hiveUsage)
		}
		mode, args = args[0], args[1:]
	default:
		return errors.New(hiveUsage)
	}
	if fs.Parse(args) != nil || fs.NArg() > 0 {
		return errors.New(hiveUsage)
	}
	c, companies, at, err := workCompanies(layout, *company)
	if err != nil {
		return err
	}
	if what == "" {
		return showHive(layout, c, companies, at, asJSON, out)
	}
	a, err := newApprover(c, layout, companies[at]) // keep the account even if mm switches while the person types
	if err != nil {
		return err
	}
	ctx := context.Background()
	if what == "projects" {
		return hiveProjects(ctx, a, mode, out)
	}
	body, said := map[string]any{"stop": true}, "Hive stopped."
	if what == "quiet" {
		body, said = map[string]any{"quiet": !off}, "The hive won't write to your sessions."
		if off {
			said = "The hive may write to your sessions again."
		}
	}
	if err := postHive(ctx, c, a.account, a.company, body); err != nil {
		return err
	}
	fmt.Fprintln(out, printable(a.company.Slug)+":", said)
	return nil
}

func showHive(layout paths.Layout, c *api.Client, companies []engine.CompanyView, at int, asJSON bool, out io.Writer) error {
	page, ctx := workview.Open{Tab: "Hive"}, context.Background()
	if shown, err := runApp(layout, c, companies, at, page, asJSON, out); shown {
		return err
	}
	if asJSON {
		raw, err := askWork(ctx, layout, c, companies[at].Slug, "")
		if err != nil {
			return err
		}
		var all struct{ Hive json.RawMessage }
		if err := json.Unmarshal(raw, &all); err != nil {
			return err
		}
		return writeJSON(out, all.Hive)
	}
	text, err := workview.Print(ctx, newCompany(layout, c, companies[at]), page, 100)
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, text)
	return err
}

func postHive(ctx context.Context, c *api.Client, account string, company engine.CompanyView, body map[string]any) error {
	if !slices.Contains(company.Features, "hive_v1") {
		return errors.New("this company has not announced hive support yet; check the connection and server version")
	}
	return c.DoForAccount(ctx, account, http.MethodPost, "/v1/companies/"+url.PathEscape(company.Slug)+"/hive", body, nil)
}

func hiveProjects(ctx context.Context, a *approver, mode string, out io.Writer) error {
	var result struct {
		On       bool
		Folder   string
		Projects []struct{ ID, Folder, Error string }
	}
	var body any
	method := http.MethodGet
	if mode != "status" {
		method, body = http.MethodPut, map[string]bool{"on": mode == "on"}
	}
	if err := a.client.DoForAccount(ctx, a.account, method, a.path("/hive/projects"), body, &result); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s projects: %s  %s\n", printable(a.company.Slug), map[bool]string{true: "on", false: "off"}[result.On], printable(result.Folder))
	for _, p := range result.Projects {
		fmt.Fprintf(out, "  %s  %s\n", printable(p.ID), printable(cmp.Or(p.Error, p.Folder, "not here yet")))
	}
	return nil
}
