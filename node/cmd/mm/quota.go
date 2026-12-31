package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"megamind/node/internal/agentlogin"
	"megamind/node/internal/paths"
	"megamind/node/internal/workview"
)

func runQuota(layout paths.Layout, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("quota", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var check string
	flags.Func("check", "", func(value string) error {
		if value == "" || check != "" {
			return errors.New("expected one provider")
		}
		check = value
		return nil
	})
	asJSON := flags.Bool("json", false, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return errors.New("usage: mm quota [--check PROVIDER] [--json]")
	}
	if len(args) == 0 {
		if shown, err := runApp(layout, "", workview.Open{Tab: "Quota"}, out); shown {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rows, err := agentlogin.Quotas(ctx, check)
	if err != nil {
		return err
	}
	if *asJSON {
		if err := writeJSON(out, map[string]any{"accounts": rows}); err != nil {
			return err
		}
	} else if len(rows) == 0 {
		fmt.Fprintln(out, "No Agent accounts linked. Try mm usage login anthropic work.")
	} else {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "PROVIDER\tACCOUNT\tLOGIN\tQUOTA\tSESSION USED / RESET\tWEEK USED / RESET\tREASON")
		for _, r := range rows {
			name := r.Name
			if name == "" {
				name = "-"
			}
			if r.Active {
				name += " *"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Provider, name, r.Kind, r.State, quotaWindow(r.Session), quotaWindow(r.Weekly), r.Reason)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		fmt.Fprintln(out, "* Agent profile default. Reset times are local. No accounts were switched.")
	}
	if check != "" && (len(rows) != 1 || !rows[0].Active || rows[0].State != "available") {
		return errNotReady
	}
	return nil
}

func quotaWindow(w *agentlogin.Window) string {
	if w == nil {
		return "-"
	}
	reset := "?"
	if w.Resets > 0 {
		reset = time.UnixMilli(w.Resets).Format("Jan 02 15:04")
	}
	return fmt.Sprintf("%g%% / %s", w.Used, reset)
}
