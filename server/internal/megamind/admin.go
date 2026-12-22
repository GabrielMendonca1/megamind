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

// Admin serves PocketBase's admin page for the company in dir until ctx ends:
// its records, logs and backups. The server itself never serves that page.
// The password works while this runs. Changes reach the running server at
// once, except the settings, which it reads when it starts.
func Admin(ctx context.Context, dir string, settings Settings, listen string, ready func(url, email, password string)) error {
	app := core.NewBaseApp(core.BaseAppConfig{DataDir: dir})
	app.Store().Set(companyKey, newState(settings))
	defer app.ResetBootstrapState()
	if err := app.Bootstrap(); err != nil {
		return err
	}
	if err := app.RunAllMigrations(); err != nil {
		return err
	}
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
