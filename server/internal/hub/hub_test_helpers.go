//go:build testing

package hub

// SetCollectionAuthSettings reapplies the auth settings (tests only).
func (h *Hub) SetCollectionAuthSettings() error {
	return setCollectionAuthSettings(h)
}
