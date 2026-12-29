// Package presence proves that the person at this computer agreed to something:
// a key in the Mac's security chip signs it, and the chip does so only after
// their fingerprint or password. An Agent with the person's whole account cannot
// make that signature.
package presence

import "errors"

var (
	// ErrUnavailable: no such chip, another system, or an mm built without the helper.
	ErrUnavailable = errors.New("this computer cannot ask for a fingerprint")
	// ErrRefused: the person cancelled, or it was not them.
	ErrRefused = errors.New("not confirmed")
)

// Key is a key of this Mac. Blob is of use only to its chip.
type Key struct {
	Blob   string `json:"blob"`
	Public string `json:"public"` // base64 of the uncompressed P-256 point
}
