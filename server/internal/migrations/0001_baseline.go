package migrations

import (
	_ "embed"
	"os"
	"strings"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// The baseline is the whole hub schema: the collections (0001_baseline.json,
// with their ids, rules and indexes) and the raw tables (0001_baseline.sql).
// It replaces the 79 migrations of the old schema. A fresh database starts
// here; a database that ran the old migrations already has this schema
// except the items model, which 0002_items.go adds while converting its data.

//go:embed 0001_baseline.json
var baselineCollections []byte

//go:embed 0001_baseline.sql
var baselineSQL string

// TempAdminEmail is the superuser of a fresh hub that was given no
// USER_EMAIL / USER_PASSWORD.
const TempAdminEmail = "_@b.b"

func init() {
	m.Register(baseline, nil, "0001_baseline.go")
}

func baseline(app core.App) error {
	if _, err := app.FindCollectionByNameOrId("mm_agents"); err == nil {
		return nil // an existing hub: 0002_items.go converts it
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
	settings.Meta.AppName = megamind.Name()
	settings.Meta.HideControls = true
	settings.Logs.MinLevel = 4
	if err := app.Save(settings); err != nil {
		return err
	}
	superusers, err := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		return err
	}
	superuser := core.NewRecord(superusers)
	email, _ := GetEnv("USER_EMAIL")
	password, _ := GetEnv("USER_PASSWORD")
	given := email != "" && password != ""
	if email == "" {
		email = TempAdminEmail
	}
	superuser.SetEmail(email)
	if password != "" {
		superuser.SetPassword(password)
	} else {
		superuser.SetRandomPassword()
	}
	if given {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		user := core.NewRecord(users)
		user.SetEmail(email)
		user.SetPassword(password)
		user.SetVerified(true)
		if err := app.Save(user); err != nil {
			return err
		}
	}
	return app.Save(superuser)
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

// GetEnv retrieves an environment variable with a "BESZEL_HUB_" prefix, or
// falls back to the unprefixed key.
func GetEnv(key string) (value string, exists bool) {
	if value, exists = os.LookupEnv("BESZEL_HUB_" + key); exists {
		return value, exists
	}
	return os.LookupEnv(key)
}
