package migrations

import (
	"database/sql"
	"errors"

	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

func init() {
	readRule := `@request.auth.id != ""`
	writeRule := readRule + ` && @request.auth.role != "readonly"`

	m.Register(func(app core.App) error {
		if _, err := app.FindCollectionByNameOrId("board_items"); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		collection := core.NewBaseCollection("board_items")
		collection.ListRule = &readRule
		collection.ViewRule = &readRule
		collection.CreateRule = &writeRule
		collection.UpdateRule = &writeRule
		collection.DeleteRule = &writeRule
		collection.Fields.Add(&core.TextField{Name: "cliente", Required: true})
		collection.Fields.Add(&core.TextField{Name: "frente"})
		collection.Fields.Add(&core.SelectField{
			Name:      "fase",
			Required:  true,
			MaxSelect: 1,
			Values:    []string{"lead", "proposta", "ativo", "pausado", "encerrado"},
		})
		collection.Fields.Add(&core.TextField{Name: "responsavel"})
		collection.Fields.Add(&core.NumberField{Name: "receita_mensal"})
		collection.Fields.Add(&core.TextField{Name: "proximo_marco"})
		collection.Fields.Add(&core.DateField{Name: "marco_data"})
		return app.Save(collection)
	}, func(app core.App) error {
		collection, err := app.FindCollectionByNameOrId("board_items")
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		return app.Delete(collection)
	})
}
