package migrations

import (
	_ "embed"
	"errors"
	"strings"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The baseline is the whole schema of a company: the collections
// (0001_baseline.json, with their ids, rules and indexes) and the raw tables
// (0001_baseline.sql). The next change of the schema is 0005_<what>.go: companies
// from before the baseline ran files 0002 to 0004, and never run a name twice.

//go:embed 0001_baseline.json
var baselineCollections []byte

//go:embed 0001_baseline.sql
var baselineSQL string

func init() {
	m.Register(baseline, nil, "0001_baseline.go")
}

func baseline(app core.App) error {
	if _, err := app.FindCollectionByNameOrId("mm_agents"); err == nil {
		if app.HasTable("mm_requests") {
			return errors.New("this database is from the old hub: convert it with the server of commit 501d0b1 first")
		}
		return nil // converted by that server
	}
	if err := app.ImportCollectionsByMarshaledJSON(baselineCollections, false); err != nil {
		return err
	}
	for _, statement := range strings.Split(baselineSQL, ";\n") {
		if strings.TrimSpace(stripComments(statement)) == "" {
			continue
		}
		if _, err := app.DB().NewQuery(statement).Execute(); err != nil {
			return err
		}
	}
	settings := app.Settings()
	settings.Meta.AppName = megamind.Name(app)
	settings.Meta.HideControls = true
	settings.Logs.MinLevel = 4
	return app.Save(settings)
}

func stripComments(statement string) string {
	lines := []string{}
	for _, line := range strings.Split(statement, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
