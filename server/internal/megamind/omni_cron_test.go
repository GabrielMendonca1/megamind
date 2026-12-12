//go:build testing

package megamind

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/stretchr/testify/require"
)

type omniCronLogApp struct {
	core.App
	logger *slog.Logger
}

func (a omniCronLogApp) Logger() *slog.Logger { return a.logger }

func TestOmniCronsLogStorageErrors(t *testing.T) {
	app, err := tests.NewTestApp()
	require.NoError(t, err)
	t.Cleanup(app.Cleanup)
	var output bytes.Buffer
	logging := omniCronLogApp{app, slog.New(slog.NewTextHandler(&output, nil))}
	// Simulate missing storage in this disposable database.
	for _, table := range []string{"mm_device_enrollments", "mm_requests", "mm_messages"} {
		_, err := app.DB().NewQuery("ALTER TABLE " + table + " RENAME TO unavailable_" + table).Execute()
		require.NoError(t, err)
	}
	omniEnrollmentCleanup(logging)
	omniExpire(logging)
	require.Contains(t, output.String(), "omni enrollment cleanup failed")
	require.Contains(t, output.String(), "omni expiry lookup failed")
	require.Contains(t, output.String(), "collection=mm_requests")
	require.Contains(t, output.String(), "omni expiry delete failed")
	require.Contains(t, output.String(), "collection=mm_messages")
}
