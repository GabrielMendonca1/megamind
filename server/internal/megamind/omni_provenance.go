package megamind

import "github.com/pocketbase/pocketbase/core"

// The device must come from the authenticated principal, never from an item or
// a session looked up at delivery time. Browser-authored items are non-OAuth.
func omniSenderVia(device *core.Record) string {
	if device != nil && device.GetString("source") == "oauth" {
		return "oauth"
	}
	return "device"
}

// Persisted provenance is optional as a pair. In particular, the owner on a
// legacy record does not establish which credential was used to send it.
func omniKnownSender(owner, via string) bool {
	return owner != "" && (via == "oauth" || via == "device")
}

func omniWithSender(item map[string]any, owner, via string) map[string]any {
	if omniKnownSender(owner, via) {
		item["from_owner_id"], item["from_via"] = owner, via
	}
	return item
}

// omniSameOwner compares persisted actor IDs, not the credential or sender's session.
func omniSameOwner(sender, recipient string) bool {
	return sender != "" && sender == recipient
}

func omniWithSelf(item map[string]any, sender, recipient string) map[string]any {
	if omniSameOwner(sender, recipient) {
		item["from_self"] = true
	}
	return item
}

func omniCopySender(item, source map[string]any) map[string]any {
	return omniWithSender(item, omniArgString(source, "from_owner_id"), omniArgString(source, "from_via"))
}
