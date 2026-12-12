//go:build !testing

package remote

import "testing"

// Release builds carry no test trust hook, whatever the environment says.
func TestReleaseBuildHasNoTestTrust(t *testing.T) {
	t.Setenv("MEGAMIND_TEST_CA", "/nonexistent/ca.pem")
	if testTransport != nil || NewHTTPClient().Transport != nil {
		t.Fatal("a release build has a test transport")
	}
}
