//go:build testing

package megamind_test

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/stretchr/testify/require"
)

func omniOpenEventStream(t *testing.T, a *omniTestAPI, token string, timeout time.Duration) *bufio.Reader {
	t.Helper()
	server := httptest.NewTLSServer(a.mux)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/omni/events", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := server.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = res.Body.Close() })
	require.Equal(t, http.StatusOK, res.StatusCode)
	stream := bufio.NewReader(res.Body)
	connected, err := stream.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, ": connected\n", connected)
	separator, err := stream.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "\n", separator)
	return stream
}

func TestOmniEventStreamsCloseOnAccessChange(t *testing.T) {
	for _, change := range []string{"device revoke", "device delete", "user downgrade", "user delete"} {
		t.Run(change, func(t *testing.T) {
			a := newOmniTestAPI(t)
			token, id := a.enroll(t)
			stream := omniOpenEventStream(t, a, token, 5*time.Second)
			switch change {
			case "device revoke":
				omniJSON(t, a.request("POST", "/api/omni/devices/"+id+"/revoke", a.token, nil), 200)
			case "device delete":
				device, err := a.app.FindRecordById("mm_devices", id)
				require.NoError(t, err)
				require.NoError(t, a.app.Delete(device))
			case "user downgrade":
				a.user.Set("role", "readonly")
				require.NoError(t, a.app.Save(a.user))
			case "user delete":
				require.NoError(t, a.app.Delete(a.user))
			}
			_, err := stream.ReadByte()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestOmniEventHeartbeatRevalidatesDevice(t *testing.T) {
	a := newOmniTestAPI(t)
	token, id := a.enroll(t)
	stream := omniOpenEventStream(t, a, token, 35*time.Second)
	// Simulate expiry without a record hook. The next heartbeat must close,
	// rather than send a keepalive to the now-invalid credential.
	_, err := a.app.DB().NewQuery("UPDATE mm_devices SET expires_at = '2000-01-01 00:00:00.000Z' WHERE id = {:id}").
		Bind(dbx.Params{"id": id}).Execute()
	require.NoError(t, err)
	_, err = stream.ReadByte()
	require.ErrorIs(t, err, io.EOF)
}
