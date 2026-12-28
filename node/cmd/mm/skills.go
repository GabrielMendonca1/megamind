package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"unicode"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
)

const skillsUsage = "usage: mm skills [--json]\n       mm skills publish FOLDER [--company SLUG]\n       mm skills remove NAME [--company SLUG]"

// skillMaxBytes keeps the request, in base64, under what the server takes.
const skillMaxBytes = 5 << 20

// runSkills lists the skills of the companies, and publishes or removes one.
// Agents of every member read them (docs/skills-over-mcp.md); only an owner
// changes them, which the server checks.
func runSkills(layout paths.Layout, args []string, out io.Writer) error {
	if len(args) == 0 || (args[0] != "publish" && args[0] != "remove") {
		return listSkills(layout, args, out)
	}
	command, args := args[0], args[1:]
	var company, target string
	for i := 0; i < len(args); i++ {
		value, inline := strings.CutPrefix(args[i], "--company=")
		switch {
		case inline:
			company = value
		case args[i] == "--company" && i+1 < len(args):
			i++
			company = args[i]
		case target == "" && !strings.HasPrefix(args[i], "-"):
			target = args[i]
		default:
			return errors.New(skillsUsage)
		}
	}
	if target == "" {
		return errors.New(skillsUsage)
	}
	name, files := target, map[string][]byte(nil)
	if command == "publish" {
		folder, err := filepath.Abs(target)
		if err != nil {
			return err
		}
		name = filepath.Base(folder)
		if files, err = readSkill(folder); err != nil {
			return err
		}
	}
	c, err := api.Dial(layout)
	if err != nil {
		return errors.New("mm is not running on this computer: start it with mm daemon")
	}
	ctx := context.Background()
	if company == "" {
		var list []engine.CompanyView
		if err := c.Do(ctx, http.MethodGet, "/v1/companies", nil, &list); err != nil {
			return err
		}
		if len(list) != 1 {
			slugs := []string{}
			for _, one := range list {
				slugs = append(slugs, one.Slug)
			}
			return fmt.Errorf("say which company with --company (%s)", strings.Join(slugs, ", "))
		}
		company = list[0].Slug
	}
	at := "/v1/skills/" + url.PathEscape(company) + "/" + url.PathEscape(name)
	if command == "remove" {
		if err := c.Do(ctx, http.MethodDelete, at, nil, nil); err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s is no longer a skill of %s.\n", name, company)
		return err
	}
	if err := c.Do(ctx, http.MethodPut, at, map[string]any{"files": files}, nil); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Published %s to %s, files: %d. The agents of its members can read it now.\n", name, company, len(files))
	return err
}

// readSkill is what the server would serve of a folder: no hidden files, and
// nothing listed in .skillignore. Those never leave this computer.
func readSkill(folder string) (map[string][]byte, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	ignored := map[string]bool{}
	list, err := root.ReadFile(".skillignore")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for line := range strings.Lines(string(list)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			ignored[strings.TrimSuffix(line, "/")] = true
		}
	}
	files, total := map[string][]byte{}, 0
	err = fs.WalkDir(root.FS(), ".", func(file string, d fs.DirEntry, err error) error {
		if err != nil || file == "." {
			return err
		}
		excluded := strings.HasPrefix(d.Name(), ".") || ignored[file]
		if excluded && d.IsDir() {
			return fs.SkipDir
		}
		if excluded || d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is a link or a special file, which a skill cannot have (.skillignore leaves it out)", file)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if total += int(info.Size()); info.Size() > 1<<20 || total > skillMaxBytes {
			return fmt.Errorf("%s is too much: a file has up to 1 MiB and a published skill up to 5 (.skillignore leaves files out)", file)
		}
		files[file], err = root.ReadFile(filepath.FromSlash(file))
		return err
	})
	if err == nil && files["SKILL.md"] == nil {
		err = fmt.Errorf("%s has no SKILL.md", folder)
	}
	return files, err
}

func listSkills(layout paths.Layout, args []string, out io.Writer) error {
	asJSON, err := jsonFlag("skills", args)
	if err != nil {
		return errors.New(skillsUsage)
	}
	c, err := api.Dial(layout)
	if err != nil {
		return errors.New("mm is not running on this computer: start it with mm daemon")
	}
	type skill struct {
		Company     string `json:"company"`
		Name        string `json:"name"`
		Description string `json:"description"`
		URI         string `json:"uri"`
	}
	var page struct {
		Skills []struct {
			Company, URI string
			Frontmatter  struct{ Name, Description string }
		}
	}
	if err := c.Do(context.Background(), http.MethodGet, "/v1/skills", nil, &page); err != nil {
		return err
	}
	if asJSON {
		list := make([]skill, len(page.Skills))
		for i, s := range page.Skills {
			list[i] = skill{s.Company, s.Frontmatter.Name, s.Frontmatter.Description, s.URI}
		}
		return writeJSON(out, list)
	}
	if len(page.Skills) == 0 {
		_, err = fmt.Fprintln(out, "No skills. An owner publishes one with mm skills publish FOLDER.")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	for _, s := range page.Skills {
		fmt.Fprintf(table, "%s\t%s\t%s\n", s.Company, s.Frontmatter.Name, shortLine(s.Frontmatter.Description, 90))
	}
	return table.Flush()
}

// shortLine is one printable line of what somebody else wrote.
func shortLine(s string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)), " "))
	if len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return string(runes)
}
