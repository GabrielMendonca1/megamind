// Package setup configures one named MCP server without starting a daemon.
package setup

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

var errConflict = errors.New("config changed")

type FS interface {
	Read(string) (Snapshot, error)
	MkdirAll(string, fs.FileMode) error
	Backup(string, []byte) error
	WriteAtomic(string, []byte, fs.FileMode, func() error) error
	Remove(string) error
}

type Options struct {
	FS                                FS
	Home, CodexHome, Command, APIFile string
	// MuseConfig is Muse Code's config folder ($XDG_CONFIG_HOME/muse, else
	// ~/.config/muse); empty uses the default under Home.
	MuseConfig string
	Now        func() time.Time
	// Probe returns the feature list from the running daemon without starting it.
	Probe func() ([]string, error)
	// Hooks also installs the delivery hooks of each client (§10).
	Hooks bool
}

type Result struct{ Client, File, Action, Reason, Backup, Diff string }

type change struct {
	data                []byte
	oldCommand, preview string
	replaced            bool
}

// withDefaults fills what only tests replace.
func (o Options) withDefaults() Options {
	if o.FS == nil {
		o.FS = OSFS{}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Run configures one client, or "all".
func (o Options) Run(name string, dry bool) ([]Result, error) {
	chosen := clients
	if name != "all" {
		c, ok := clientNamed(name)
		if !ok {
			return nil, fmt.Errorf("unknown setup client %q", name)
		}
		chosen = []client{c}
	}
	o = o.withDefaults()
	var results []Result
	var errs []error
	for _, c := range chosen {
		r, err := o.configure(c, dry)
		results, errs = append(results, r), append(errs, err)
		if o.Hooks && c.hooksFile != nil {
			r, err := o.configureHooks(c, dry)
			results, errs = append(results, r), append(errs, err)
		}
	}
	return results, errors.Join(errs...)
}

// Remove takes mm out of one client: the megamind MCP entry and the
// delivery hooks whose command runs `mm deliver`. Everything else in each
// file is kept byte for byte; a changed file is backed up first.
func (o Options) Remove(name string) ([]Result, error) {
	c, ok := clientNamed(name)
	if !ok {
		return nil, fmt.Errorf("unknown setup client %q", name)
	}
	o = o.withDefaults()
	if c.file == nil {
		return []Result{{Client: name, File: o.APIFile, Action: "unchanged", Reason: "the Agent finds mm by itself"}}, nil
	}
	r, err := o.apply(Result{Client: name, File: c.file(o)}, name, c.remove, false)
	results, errs := []Result{removed(r)}, []error{err}
	if c.hooksFile != nil {
		r, err := o.apply(Result{Client: name + " hooks", File: c.hooksFile(o)}, name, func(before []byte) (change, error) { return editHooks(before, o.Command, name, nil) }, false)
		results, errs = append(results, removed(r)), append(errs, err)
	}
	return results, errors.Join(errs...)
}

func removed(r Result) Result {
	switch r.Action {
	case "created", "replaced":
		r.Action, r.Reason = "removed", "removed the megamind entry"
	case "unchanged":
		r.Reason = "megamind not configured"
	}
	return r
}

func (o Options) configure(c client, dry bool) (Result, error) {
	if c.file != nil {
		return o.apply(Result{Client: c.name, File: c.file(o)}, c.name, func(before []byte) (change, error) { return c.edit(before, o.Command) }, dry)
	}
	r := Result{Client: c.name, File: o.APIFile, Action: "skipped", Reason: "the Agent cannot find mm: api.json or daemon unavailable"}
	if o.Probe != nil {
		if features, err := o.Probe(); err == nil {
			r.Reason = "the Agent finds mm (features: " + strings.Join(features, ", ") + ")"
		} else {
			r.Reason = "the Agent cannot find mm: " + err.Error()
		}
	}
	return r, nil
}

// apply edits one client file with the backup, dry-run and conflict rules.
func (o Options) apply(r Result, client string, edit func([]byte) (change, error), dry bool) (Result, error) {
	fail := func(reason string) (Result, error) {
		r.Action = "skipped"
		r.Reason = reason
		return r, fmt.Errorf("%s: %s", client, reason)
	}
	snapshot, err := o.FS.Read(r.File)
	before, mode := snapshot.Data, snapshot.Mode
	exists := !errors.Is(err, fs.ErrNotExist)
	unreadable := func() (Result, error) { return fail(fmt.Sprintf("unreadable config %s (left unchanged)", r.File)) }
	conflict := func() (Result, error) {
		return fail(fmt.Sprintf("conflict: %s changed while mm setup ran — close %s and run mm setup again", r.File, client))
	}
	if errors.Is(err, errConflict) {
		return conflict()
	}
	if err != nil && exists {
		return unreadable()
	}
	if !exists {
		mode = 0600
	}
	c, err := edit(before)
	if err != nil {
		return fail(fmt.Sprintf("unreadable config %s (unparseable, left untouched)", r.File))
	}
	if bytes.Equal(c.data, before) {
		r.Action = "unchanged"
		r.Reason = "megamind already configured"
		return r, nil
	}
	r.Action = "created"
	r.Reason = "added megamind entry"
	if c.replaced {
		r.Action = "replaced"
		r.Reason = "updated megamind entry"
		if c.oldCommand != "" {
			r.Reason += fmt.Sprintf(" (old command: %q)", c.oldCommand)
		}
	}
	if dry {
		// Only preview the owned entry. An old env or unrelated config can contain credentials.
		var d strings.Builder
		fmt.Fprintf(&d, "--- %s\n+++ %s\n@@ megamind @@\n", r.File, r.File)
		if c.replaced {
			d.WriteString("-  previous megamind entry (values omitted)\n")
		}
		for _, line := range strings.Split(strings.TrimRight(c.preview, "\r\n"), "\n") {
			fmt.Fprintf(&d, "+  %s\n", strings.TrimSuffix(line, "\r"))
		}
		r.Diff = d.String()
		return r, nil
	}
	if err := o.FS.MkdirAll(filepath.Dir(r.File), 0700); err != nil {
		return fail("could not create config directory: " + err.Error())
	}
	// Hash the original snapshot before handing data to the writer.
	digest := sha256.Sum256(before)
	if exists {
		now := o.Now().UTC()
		for i := range 60 {
			backup := r.File + ".megamind-bak-" + now.Add(time.Duration(i)*time.Second).Format("20060102T150405Z")
			err = o.FS.Backup(backup, before)
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			if err != nil {
				return fail("could not back up config: " + err.Error())
			}
			r.Backup = backup
			break
		}
		if r.Backup == "" {
			return fail("could not reserve a backup path")
		}
	}
	verify := func() error {
		latest, err := o.FS.Read(r.File)
		if !exists && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if !exists || err != nil || latest.Size != snapshot.Size || !latest.Mtime.Equal(snapshot.Mtime) || sha256.Sum256(latest.Data) != digest {
			return errConflict
		}
		return nil
	}
	if err := o.FS.WriteAtomic(r.File, c.data, mode, verify); err != nil {
		if errors.Is(err, errConflict) {
			var cleanup error
			if r.Backup != "" {
				cleanup = o.FS.Remove(r.Backup)
				if cleanup == nil || errors.Is(cleanup, fs.ErrNotExist) {
					r.Backup = ""
					cleanup = nil
				}
			}
			result, err := conflict()
			if cleanup != nil {
				err = errors.Join(err, fmt.Errorf("could not remove backup: %w", cleanup))
			}
			return result, err
		}
		return fail("could not replace config: " + err.Error())
	}
	return r, nil
}
