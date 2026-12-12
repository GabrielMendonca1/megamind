package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// A chat message can carry files (images, audio, anything). The stored names
// are PB file names; attachments_meta keeps the original name, the size and the
// mime type the uploader declared, which the file field does not store.
func init() {
	m.Register(func(app core.App) error {
		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		if messages.Fields.GetByName("attachments") != nil {
			return nil
		}
		messages.Fields.Add(
			// Protected: the generic /api/files route refuses to serve these
			// without a PB file token; the download route of the chat reads the
			// filesystem itself, after the channel read rule.
			&core.FileField{Name: "attachments", MaxSelect: 10, MaxSize: 25 << 20, Protected: true},
			&core.JSONField{Name: "attachments_meta", MaxSize: 8 << 10},
		)
		// A message whose content is a file carries no text: the body stays
		// mandatory in the handlers, which only accept an empty one with at
		// least one attachment.
		if body, ok := messages.Fields.GetByName("body").(*core.TextField); ok {
			body.Required = false
		}
		return app.Save(messages)
	}, func(app core.App) error {
		messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
		if err != nil {
			return err
		}
		messages.Fields.RemoveByName("attachments")
		messages.Fields.RemoveByName("attachments_meta")
		if body, ok := messages.Fields.GetByName("body").(*core.TextField); ok {
			body.Required = true
		}
		return app.Save(messages)
	})
}
