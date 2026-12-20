// Package hub boots the Megamind hub: a PocketBase app with the Megamind
// auth settings, routes and pages.
package hub

import (
	"errors"
	"os"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/henrygd/beszel/internal/site"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

// DataDir is the default data directory. Deployments mount /beszel_data and
// run /beszel from /, so the name stays.
const DataDir = "beszel_data"

// Hub is the application. It embeds the PocketBase app.
type Hub struct {
	core.App
}

// NewHub binds the Megamind setup to app. It runs once the database is
// migrated (on serve, or right away for an already bootstrapped test app).
func NewHub(app core.App) *Hub {
	h := &Hub{App: app}
	_ = onAfterBootstrapAndMigrations(app, initialize)
	// Megamind authorization reads users.role (admin, user, readonly).
	app.OnRecordCreate("users").BindFunc(defaultUserRole)
	return h
}

// onAfterBootstrapAndMigrations runs fn after the database is set up and
// migrated. PocketBase runs OnBootstrap before migrations, so a serving app
// uses OnServe; a tests.TestApp is already bootstrapped and never serves.
func onAfterBootstrapAndMigrations(app core.App, fn func(app core.App) error) error {
	if app.IsBootstrapped() {
		return fn(app)
	}
	app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		if err := fn(e.App); err != nil {
			return err
		}
		return e.Next()
	})
	return nil
}

// StartHub registers the routes and starts the PocketBase server.
func (h *Hub) StartHub() error {
	h.App.OnServe().BindFunc(func(e *core.ServeEvent) error {
		if err := megamind.OnServe(e); err != nil {
			return err
		}
		site.Register(e)
		if err := e.Next(); err != nil {
			return err
		}
		megamind.ApplyCollectionAlias(e)
		return nil
	})
	pb, ok := h.App.(*pocketbase.PocketBase)
	if !ok {
		return errors.New("not a pocketbase app")
	}
	return pb.Start()
}

func defaultUserRole(e *core.RecordEvent) error {
	if e.Record.GetString("role") == "" {
		e.Record.Set("role", "user")
	}
	return e.Next()
}

// initialize applies the settings and auth configuration on every boot.
func initialize(app core.App) error {
	settings := app.Settings()
	// APP_URL is the public origin used in e-mail links (password reset).
	if appURL, ok := os.LookupEnv("APP_URL"); ok {
		settings.Meta.AppURL = appURL
	}
	megamind.ApplyEmailCodeRateLimits(settings)
	if err := app.Save(settings); err != nil {
		return err
	}
	return setCollectionAuthSettings(app)
}

// setCollectionAuthSettings configures how people sign in: e-mail and
// password (unless DISABLE_PASSWORD_AUTH=true), the optional e-mail code,
// the password reset template. Users are created by an admin, never by
// self sign-up, and MFA stays off.
func setCollectionAuthSettings(app core.App) error {
	megamind.Mount(app)
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	superusers, err := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		return err
	}
	users.PasswordAuth.Enabled = os.Getenv("DISABLE_PASSWORD_AUTH") != "true"
	users.PasswordAuth.IdentityFields = []string{"email"}
	users.CreateRule = nil
	users.OTP.Length = 6
	users.OTP.Enabled = false
	users.MFA.Enabled = false
	superusers.OTP.Length = 6
	superusers.OTP.Enabled = false
	superusers.MFA.Enabled = false
	// Runs after the OTP reset above so it can enable OTP without MFA.
	megamind.ApplyEmailCodeLogin(users)
	megamind.ApplyPasswordResetTemplate(users)
	if err := app.Save(superusers); err != nil {
		return err
	}
	return app.Save(users)
}
