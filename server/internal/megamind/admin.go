package megamind

import (
	"context"
	"fmt"
	"strings"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/security"
)

const adminEmail = "operator@megamind.invalid"

// openBeside opens a company's file next to the server that runs it: no
// routes and no background work.
func openBeside(dir string, settings Settings) (core.App, error) {
	app := newApp(dir, settings)
	err := app.Bootstrap()
	if err == nil {
		err = app.RunAllMigrations()
	}
	if err != nil {
		_ = app.ResetBootstrapState()
		return nil, err
	}
	return app, nil
}

// Smoke prepares a check of a server in production (e2e/prod-matrix.sh):
// "token" is a connector token of owner for 15 minutes, "revoke" ends those
// tokens, "room" makes the private room of the check.
func Smoke(dir string, settings Settings, action, owner string) (token string, err error) {
	app, err := openBeside(dir, settings)
	if err != nil {
		return "", err
	}
	defer app.ResetBootstrapState()
	err = app.RunInTransaction(func(tx core.App) (err error) {
		switch action {
		case "token":
			token, err = omniSmokeOAuthToken(tx, owner)
		case "revoke":
			err = omniSmokeOAuthRevoke(tx)
		case "room":
			err = omniEnsurePrivateRoom(tx, SmokeRoom, owner)
		default:
			err = fmt.Errorf("unknown check %q", action)
		}
		return err
	})
	return token, err
}

// Admin serves PocketBase's admin page for the company in dir until ctx ends:
// its records, logs and backups. The server itself never serves that page.
// The password works while this runs. Changes reach the running server at
// once, except the settings, which it reads when it starts.
func Admin(ctx context.Context, dir string, settings Settings, listen string, ready func(url, email, password string)) error {
	app, err := openBeside(dir, settings)
	if err != nil {
		return err
	}
	defer app.ResetBootstrapState()
	omniChatBindHandleRule(app)

	superusers, err := app.FindCollectionByNameOrId(core.CollectionNameSuperusers)
	if err != nil {
		return err
	}
	operator, err := app.FindAuthRecordByEmail(superusers, adminEmail)
	if err != nil {
		operator = core.NewRecord(superusers)
		operator.SetEmail(adminEmail)
	}
	password := security.RandomString(24)
	operator.SetPassword(password)
	if err := app.Save(operator); err != nil {
		return err
	}
	// The last superuser cannot be deleted; an unknown password is as good.
	defer func() {
		operator.SetPassword(security.RandomString(48))
		if e := app.Save(operator); e != nil {
			fmt.Println("the admin password could not be changed back:", e)
		}
	}()

	app.OnServe().BindFunc(func(e *core.ServeEvent) error {
		e.InstallerFunc = nil
		if err := e.Next(); err != nil {
			return err
		}
		// In a container it listens on every address; the port is the host's.
		ready("http://"+strings.Replace(listen, "0.0.0.0", "127.0.0.1", 1)+"/_/", adminEmail, password)
		return nil
	})
	defer context.AfterFunc(ctx, func() {
		_ = app.OnTerminate().Trigger(&core.TerminateEvent{App: app}, func(*core.TerminateEvent) error { return nil })
	})()
	return apis.Serve(app, apis.ServeConfig{HttpAddr: listen, AllowedOrigins: []string{"http://" + listen}})
}
