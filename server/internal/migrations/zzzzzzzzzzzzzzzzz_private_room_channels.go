package migrations

import (
	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// chatChannelMax bounds mm_chat_messages.channel. The longest value is a
// private room channel "private:<owner>:<room>": 8 + 15 (user id) + 1 + 63
// (private room key) = 87 characters.
const chatChannelMax = 128

func init() {
	m.Register(privateRoomChannelsUp, privateRoomChannelsDown)
}

// privateRoomChannelsUp widens mm_chat_messages.channel for private room
// channels, adds the hidden room_routed stamp that this hub sets on every
// message it writes, and moves the group-channel messages of private rooms
// to the owners' channels (megamind.RepairPrivateRoomChannels, which the hub
// also runs at every start). A hub without private rooms changes no row.
func privateRoomChannelsUp(app core.App) error {
	messages, err := app.FindCollectionByNameOrId("mm_chat_messages")
	if err != nil {
		return err
	}
	changed := false
	if field, ok := messages.Fields.GetByName("channel").(*core.TextField); ok && field.Max < chatChannelMax {
		field.Max = chatChannelMax
		changed = true
	}
	if messages.Fields.GetByName("room_routed") == nil {
		messages.Fields.Add(&core.BoolField{Name: "room_routed", Hidden: true})
		changed = true
	}
	if changed {
		if err := app.Save(messages); err != nil {
			return err
		}
	}
	return megamind.RepairPrivateRoomChannels(app)
}

// privateRoomChannelsDown changes nothing. Moved messages stay on their
// private channel: moving them back to the group channel would expose them to
// every member again. The channel field keeps its wider limit because stored
// private channels may already be longer than the previous 80 characters, and
// room_routed stays so a later start can still tell old rows from new ones.
func privateRoomChannelsDown(core.App) error {
	return nil
}
