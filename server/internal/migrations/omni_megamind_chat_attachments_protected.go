package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// Chat files are protected: without this, PB's generic /api/files route serves
// any attachment by its stored name to an anonymous caller, bypassing the DM
// read rule. The download route of the chat reads the filesystem itself, after
// checking the channel, so it is unaffected. Separate migration because a
// database created before this change already ran the one that adds the field.
func init() {
	m.Register(func(app core.App) error {
		return omniChatAttachmentsProtected(app, true)
	}, func(app core.App) error {
		return omniChatAttachmentsProtected(app, false)
	})
}

func omniChatAttachmentsProtected(app core.App, protected bool) error {
	messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
	if err != nil {
		return err
	}
	field, ok := messages.Fields.GetByName("attachments").(*core.FileField)
	if !ok || field.Protected == protected {
		return nil
	}
	field.Protected = protected
	return app.Save(messages)
}
