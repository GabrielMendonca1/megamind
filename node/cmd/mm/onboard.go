package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/mcp"
	"megamind/node/internal/paths"
)

func onboard(layout paths.Layout, args []string, in io.Reader, out, diagnostics io.Writer) error {
	if len(args) > 0 && args[0] == "approve" {
		return onboardApprove(layout, args[1:], in, out)
	}
	flags := flag.NewFlagSet("onboard", flag.ContinueOnError)
	company := flags.String("company", "", "only plan for this company")
	jsonPlan := flags.Bool("json", false, "print the plan as JSON")
	dry := flags.Bool("dry-run", false, "show the plan without changing folders or the map")
	yes := flags.Bool("yes", false, "accept the displayed matches and moves without prompting (never clone)")
	var roots []string
	flags.Func("scan-root", "set an extra scan root (repeat to set the full list)", func(root string) error { roots = append(roots, root); return nil })
	undo := flags.String("undo", "", "reverse a plan's moves")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || (*dry && (*yes || *undo != "" || len(roots) > 0)) || (*undo != "" && (*company != "" || *yes || len(roots) > 0)) {
		return errors.New("use mm onboard [--company slug] [--json] [--dry-run|--yes] [--scan-root dir] or mm onboard --undo <plan_id>")
	}
	ctx := context.Background()
	c, err := api.Dial(layout)
	var e *engine.Engine
	if err != nil {
		if *dry {
			return errors.New("mm onboard --dry-run requires a running daemon; start mm daemon first")
		}
		l, err := inProcess(layout, "")
		if err != nil {
			return err
		}
		defer l.close()
		e = l.e
	}
	if *undo != "" {
		var result struct {
			Moved []engine.OnboardMove `json:"moved"`
		}
		if e != nil {
			result.Moved, err = e.OnboardUndo(*undo)
		} else {
			err = c.Do(ctx, http.MethodPost, "/v1/onboard/undo", map[string]string{"plan_id": *undo}, &result)
		}
		if err != nil {
			return err
		}
		if *jsonPlan {
			return writeJSON(out, result)
		}
		for _, m := range result.Moved {
			fmt.Fprintf(out, "%q → %q\n", m.From, m.To)
		}
		return nil
	}
	if len(roots) > 0 {
		if e != nil {
			_, err = e.SetOnboardScanRoots(roots)
		} else {
			err = c.Do(ctx, http.MethodPut, "/v1/onboard/scan-roots", map[string][]string{"roots": roots}, nil)
		}
		if err != nil {
			return err
		}
	}
	var plan engine.OnboardPlan
	if e != nil {
		plan, err = e.OnboardPlan(ctx, *company)
	} else {
		path := "/v1/onboard/plan"
		q := url.Values{}
		if *company != "" {
			q.Set("company", *company)
		}
		if *dry {
			q.Set("dry_run", "true")
		}
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		err = c.Do(ctx, http.MethodGet, path, nil, &plan)
	}
	if err != nil {
		return err
	}
	if *dry {
		return writeJSON(out, plan)
	}
	display := out
	if *jsonPlan {
		if err := writeJSON(out, plan); err != nil {
			return err
		}
		display = diagnostics
	}
	selection, ok, err := confirmOnboard(plan, *yes, in, display)
	if err != nil || !ok {
		return err
	}
	var result engine.OnboardResult
	if e != nil {
		result, err = e.OnboardApply(ctx, selection)
	} else {
		err = c.Do(ctx, http.MethodPost, "/v1/onboard/apply", selection, &result)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(display, "Mapped %d, moved %d, cloned %d.\n", len(result.Applied), len(result.Moved), len(result.Cloned))
	if len(result.Moved) > 0 {
		fmt.Fprintf(display, "Undo moves with: mm onboard --undo %s\n", plan.ID)
	}
	for _, f := range result.Failed {
		fmt.Fprintf(display, "%q: %s\n", f.ProjectID, f.Error)
	}
	if len(result.Failed) > 0 {
		return errors.New("some onboarding changes failed")
	}
	return nil
}

func confirmOnboard(p engine.OnboardPlan, yes bool, in io.Reader, out io.Writer) (engine.OnboardSelection, bool, error) {
	req := engine.OnboardSelection{PlanID: p.ID, Accept: []string{}, Layout: map[string]string{}, Clone: []string{}}
	fmt.Fprintf(out, "Onboarding plan %s\n", p.ID)
	if p.Partial {
		fmt.Fprintln(out, "Partial scan: some folders may not have been found.")
	}
	cloneable := map[string]bool{}
	counts := map[string]int{}
	for _, c := range p.Companies {
		for _, m := range c.Matched {
			counts[m.ProjectID]++
		}
	}
	hasMoves, hasClones := false, false
	for _, c := range p.Companies {
		fmt.Fprintf(out, "%q (%s), base %q\n", c.Name, c.Slug, c.Base)
		for _, m := range c.Matched {
			fmt.Fprintf(out, "  %s %q: %q (%s)\n", m.ProjectID, m.Title, m.Folder, m.By)
			for _, alt := range m.Alternatives {
				fmt.Fprintf(out, "    alternative: %q\n", alt)
			}
			if m.By == "already_mapped" {
				continue
			}
			id := m.ProjectID
			if counts[id] > 1 {
				id = c.Slug + "/" + id
			}
			req.Accept = append(req.Accept, id)
		}
		req.Layout[c.Slug] = "keep"
		if c.Layout.Spread {
			fmt.Fprintln(out, "  Project folders are spread across locations.")
		}
		for _, m := range c.Layout.Moves {
			fmt.Fprintf(out, "  %q → %q", m.From, m.To)
			if m.Movable != nil && !*m.Movable {
				fmt.Fprintf(out, " (not movable: %s)", m.Reason)
			}
			fmt.Fprintln(out)
		}
		if slices.Contains(c.Layout.Choices, "organize") {
			req.Layout[c.Slug] = "organize"
			hasMoves = true
		}
		for _, conflict := range c.Conflicts {
			fmt.Fprintf(out, "  conflict: %q (%s)\n", conflict.Folder, strings.Join(conflict.Projects, ", "))
		}
		for _, m := range c.Missing {
			id := c.Slug + "/" + m.ProjectID
			cloneable[id] = m.CloneURL != "" && m.Target != ""
			if cloneable[id] {
				hasClones = true
				fmt.Fprintf(out, "  missing: %s %q → %q (optional clone)\n", id, m.Title, m.Target)
			} else {
				fmt.Fprintf(out, "  missing: %s %q (no clone URL)\n", id, m.Title)
			}
		}
	}
	if yes || (len(req.Accept) == 0 && !hasClones) {
		return req, len(req.Accept) > 0, nil
	}
	fmt.Fprint(out, "Apply matches")
	if hasMoves {
		fmt.Fprint(out, " and listed moves")
	}
	fmt.Fprint(out, "? [Y/n")
	if hasMoves {
		fmt.Fprint(out, "; k = keep folders in place")
	}
	if hasClones {
		fmt.Fprint(out, "; append listed company/project IDs to y or k to opt into clones")
	}
	fmt.Fprint(out, "] ")
	sc := bufio.NewScanner(in)
	if !sc.Scan() {
		return req, false, sc.Err()
	}
	fields := strings.Fields(sc.Text())
	if len(fields) == 0 {
		return req, true, nil
	}
	switch strings.ToLower(fields[0]) {
	case "n", "no":
		return req, false, nil
	case "k", "keep":
		for slug := range req.Layout {
			req.Layout[slug] = "keep"
		}
	case "y", "yes":
	default:
		return req, false, errors.New("expected y, n or k")
	}
	for _, id := range fields[1:] {
		if !cloneable[id] {
			return req, false, fmt.Errorf("%q is not a listed clone option", id)
		}
		req.Clone = append(req.Clone, id)
	}
	return req, true, nil
}

// inputIsTerminal reports whether in is an interactive terminal.
var inputIsTerminal = func(in io.Reader) bool {
	f, ok := in.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// onboardApprove is mm onboard approve <plan_id>: the user confirms in a
// terminal and the daemon issues a single-use token, bound to that plan and
// valid for mcp.ApprovalTTL, which an agent passes to the onboard_apply MCP
// tool.
func onboardApprove(layout paths.Layout, args []string, in io.Reader, out io.Writer) error {
	if len(args) != 1 || args[0] == "" || strings.HasPrefix(args[0], "-") {
		return errors.New("use " + mcp.ApproveCommand)
	}
	planID := args[0]
	if !inputIsTerminal(in) {
		return errors.New("mm onboard approve asks for your confirmation: run it yourself in a terminal")
	}
	c, err := api.Dial(layout)
	if err != nil {
		return errors.New("mm onboard approve requires a running daemon; start mm daemon first")
	}
	minutes := int(mcp.ApprovalTTL.Minutes())
	fmt.Fprintf(out, "An agent asks to apply onboarding plan %s.\n", planID)
	fmt.Fprintf(out, "Approving lets it apply that plan once within %d minutes: map its matched folders and make the moves and clones it selects from the plan.\n", minutes)
	fmt.Fprint(out, "Approve? [y/N] ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		fmt.Fprintln(out)
		return errors.New("not approved")
	}
	if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
		return errors.New("not approved")
	}
	var issued struct {
		PlanID string `json:"plan_id"`
		Token  string `json:"approval_token"`
	}
	if err := c.Do(context.Background(), http.MethodPost, "/v1/onboard/approve", map[string]string{"plan_id": planID}, &issued); err != nil {
		return err
	}
	if issued.PlanID != planID || issued.Token == "" {
		return errors.New("the daemon did not issue an approval token")
	}
	fmt.Fprintf(out, "Approval token for plan %s (single use, valid %d minutes):\n%s\n", planID, minutes, issued.Token)
	return nil
}
