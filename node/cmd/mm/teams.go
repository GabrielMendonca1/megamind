package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"text/tabwriter"

	"megamind/node/internal/api"
	"megamind/node/internal/paths"
	"megamind/node/internal/remote"
)

const teamsUsage = "usage: mm teams [--json]\n       mm teams stop"

// runTeams lists the teams of the companies, or stops them all. Settings and
// limits change only on the server's page, by an owner.
func runTeams(layout paths.Layout, args []string, out io.Writer) error {
	stop := len(args) == 1 && args[0] == "stop"
	asJSON := false
	if !stop {
		var err error
		if asJSON, err = jsonFlag("teams", args); err != nil {
			return errors.New(teamsUsage)
		}
	}
	c, err := api.Dial(layout)
	if err != nil {
		return errors.New("mm is not running on this computer: start it with mm daemon")
	}
	var got struct {
		Companies map[string][]remote.Team `json:"companies"`
		Sessions  int                      `json:"sessions"`
		Failed    map[string]string        `json:"failed"`
	}
	if stop {
		if err := c.Do(context.Background(), http.MethodPost, "/v1/teams/stop", map[string]any{}, &got); err != nil {
			return err
		}
		fmt.Fprintf(out, "Closed %d team sessions on this computer.\n", got.Sessions)
	} else {
		if err := c.Do(context.Background(), http.MethodGet, "/v1/teams", nil, &got); err != nil {
			return err
		}
		if asJSON {
			return writeJSON(out, got)
		}
		table := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		for _, company := range slices.Sorted(maps.Keys(got.Companies)) {
			for _, t := range got.Companies[company] {
				limit := "no limit"
				if t.LimitUSD > 0 {
					limit = fmt.Sprintf("of $%.2f", t.LimitUSD)
				}
				fmt.Fprintf(table, "%s\t@%s\t%s\t$%.2f today %s\t%s\n", company, t.Name, t.State, t.SpentUSD, limit, shortLine(t.Model, 60))
			}
		}
		if err := table.Flush(); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(got.Failed)) {
		fmt.Fprintf(out, "%s: %s\n", name, shortLine(got.Failed[name], 200))
	}
	if stop && len(got.Failed) == 0 {
		fmt.Fprintln(out, "Every team is off. An owner turns them on again on the Teams page.")
	}
	if len(got.Failed) > 0 {
		return errors.New("not everything answered")
	}
	return nil
}
