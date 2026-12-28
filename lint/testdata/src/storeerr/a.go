package storeerr

import (
	"database/sql"
	"errors"
	"log"

	"github.com/pocketbase/pocketbase/core"
)

type omniFailure struct{ code string }

func dropped(app core.App, db *sql.DB, r *core.Record) {
	app.Save(r)                             // want `the error of Save is dropped`
	_ = app.Save(r)                         // want `the error of Save is dropped`
	found, _ := app.FindRecordById("a", "") // want `the error of FindRecordById is dropped`
	_ = found
	var n int
	_ = db.QueryRow("SELECT 1").Scan(&n) // want `the error of Scan is dropped`
	// lint:storeerr
	_ = app.Save(r) // want `the error of Save is dropped`
	// lint:storeerr presence never fails a request
	_ = app.Save(r)
}

// A failed lookup is not "there is none".
func asSuccess(app core.App) *omniFailure {
	_, err := app.FindRecordById("rooms", "x")
	if err != nil {
		return nil // want `FindRecordById failed and this returns success`
	}
	return nil
}

func inIf(app core.App, r *core.Record) error {
	if err := app.Save(r); err != nil {
		return nil // want `Save failed and this returns success`
	}
	return nil
}

func inCallback(app core.App, r *core.Record) func() error {
	return func() error {
		if err := app.Save(r); err != nil {
			return nil // want `Save failed and this returns success`
		}
		return nil
	}
}

func fine(app core.App, db *sql.DB, r *core.Record) (int, error) {
	if err := app.Save(r); err != nil {
		return 0, err
	}
	if _, err := app.FindRecordById("rooms", "x"); err != nil {
		log.Print(err)
		return 0, nil
	}
	if _, err := app.FindRecordById("rooms", "x"); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		return 0, nil
	}
	rows, err := db.Query("SELECT 1")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	return 0, rows.Err()
}

func cleanup(app core.App) error { return app.Save(nil) }

func every(app core.App) {
	_ = cleanup(app) // want `the error of cleanup is dropped`
	if err := cleanup(app); err != nil {
		log.Print(err)
	}
}

// Nothing to say it with: the caller asked yes or no.
func isThere(app core.App) bool {
	_, err := app.FindRecordById("rooms", "x")
	return err == nil
}
