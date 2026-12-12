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
	"strings"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
)

func joinPass(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	label := fs.String("label", "", "device label")
	asJSON := fs.Bool("json", false, "json output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: mm join <PASS_URL> [--label NAME] [--json]")
	}
	joinURL := strings.TrimSpace(fs.Arg(0))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var v engine.CompanyView
	if c, err := api.Dial(layout); err == nil {
		err = c.Do(ctx, http.MethodPost, "/v1/passes/join", map[string]string{
			"join_url": joinURL,
			"label":    *label,
		}, &v)
		if err != nil {
			return err
		}
	} else {
		l, err := inProcess(layout, "")
		if err != nil {
			return err
		}
		defer l.close()
		v, err = l.e.JoinSpacePass(ctx, joinURL, *label)
		if err != nil {
			return err
		}
	}
	if *asJSON {
		return json.NewEncoder(out).Encode(v)
	}
	exp := ""
	if v.ExpiresAt != nil {
		exp = " (expires " + v.ExpiresAt.UTC().Format(time.RFC3339) + ")"
	}
	fmt.Fprintf(out, "Joined guest space %q as %s%s\n", v.Name, v.Slug, exp)
	return nil
}

func leavePass(layout paths.Layout, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("leave", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: mm leave <SLUG>")
	}
	slug := strings.TrimSpace(fs.Arg(0))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if c, err := api.Dial(layout); err == nil {
		if err := c.Do(ctx, http.MethodDelete, "/v1/passes/"+url.PathEscape(slug), nil, nil); err != nil {
			return err
		}
	} else {
		l, err := inProcess(layout, "")
		if err != nil {
			return err
		}
		defer l.close()
		if err := l.e.LeaveSpacePass(ctx, slug); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "Left guest space %s\n", slug)
	return nil
}
