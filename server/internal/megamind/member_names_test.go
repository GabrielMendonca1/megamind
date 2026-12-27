//go:build testing

package megamind_test

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// The database fills in a unique name of six digits when nobody gives one: with
// a thousand people a new member is refused half of the time, by chance.
func TestMembersGetNamesThatDoNotRunOut(t *testing.T) {
	a := newOmniTestAPI(t)
	for _, email := range []string{"one@example.com", "two@example.com"} {
		name := omniChatUser(t, a, email, "").GetString("username")
		require.NotRegexp(t, regexp.MustCompile(`^users\d+$`), name)
		require.GreaterOrEqual(t, len(name), 20)
	}
}
