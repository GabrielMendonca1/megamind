//go:build testing

package update

import (
	"os"
	"regexp"
	"time"
)

var loopback = regexp.MustCompile(`^https://127\.0\.0\.1:[0-9]{1,5}/releases$`)

// testConfig is the testing channel's update source, read from the
// environment like the installers' fixture mode: MEGAMIND_TEST_UPDATE_URL
// (https://127.0.0.1:<port>/releases only), MM_TEST_PUBLIC_KEY (a PEM public key) and
// MEGAMIND_TEST_UPDATE_EVERY (the whole schedule, e.g. 1s). Release builds do
// not contain this file.
func testConfig() (Config, bool) {
	base := os.Getenv("MEGAMIND_TEST_UPDATE_URL")
	raw, err := os.ReadFile(os.Getenv("MM_TEST_PUBLIC_KEY"))
	if !loopback.MatchString(base) || err != nil {
		return Config{}, false
	}
	key, err := ParseKey(raw)
	if err != nil {
		return Config{}, false
	}
	every, err := time.ParseDuration(os.Getenv("MEGAMIND_TEST_UPDATE_EVERY"))
	if err != nil || every <= 0 {
		every = time.Second
	}
	return Config{
		Source:    Source{Origin: base, Key: key, Channel: "testing"},
		Timing:    Timing{First: every, Every: every, Probation: every},
		AnyPath:   true,
		Unhealthy: os.Getenv("MEGAMIND_TEST_UPDATE_UNHEALTHY"),
	}, true
}
