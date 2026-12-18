//go:build goexperiment.jsonv2

package megamind

// PocketBase v0.36's Collection.UnmarshalJSON recurses forever under the
// encoding/json v2 implementation that Go 1.27 turns on by default, so the hub
// would crash with a stack overflow on its first migration. Fail the build
// instead, with the way out in the error message.
var _ int = "PocketBase v0.36 overflows the stack under encoding/json v2: build with GOTOOLCHAIN=go1.26.3 or GOEXPERIMENT=nojsonv2"
