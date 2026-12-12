//go:build testing

package hub

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/stretchr/testify/require"
)

type containerRemoveTransport func(*http.Request) (*http.Response, error)

func (f containerRemoveTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOmniContainerRemove(t *testing.T) {
	app, err := pbtests.NewTestApp(t.TempDir())
	require.NoError(t, err)
	defer app.Cleanup()
	col, err := app.FindCollectionByNameOrId("containers")
	require.NoError(t, err)
	record := core.NewRecord(col)
	record.Id = "abcdef123456"
	record.Set("updated", time.Now().Unix())
	require.NoError(t, app.Save(record))
	old := dockerSocketClient
	t.Cleanup(func() { dockerSocketClient = old })
	calls := 0
	status := http.StatusNoContent
	dockerSocketClient = &http.Client{Transport: containerRemoveTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, http.MethodDelete, r.Method)
		require.Equal(t, "/containers/"+record.Id, r.URL.Path)
		require.Equal(t, "true", r.URL.Query().Get("force"))
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("docker error")), Header: make(http.Header)}, nil
	})}
	h := &Hub{}
	remove := func(id string) (*httptest.ResponseRecorder, error) {
		rec := httptest.NewRecorder()
		e := &core.RequestEvent{App: app}
		e.Request = httptest.NewRequest(http.MethodDelete, "/api/containers/remove?container="+id, nil)
		e.Response = rec
		return rec, h.removeContainer(e)
	}
	for _, id := range []string{"", "not-hex", "abcdef12345", strings.Repeat("a", 65), "..%2Fother"} {
		_, err := remove(id)
		require.Error(t, err)
	}
	require.Zero(t, calls)
	status = http.StatusInternalServerError
	_, err = remove(record.Id)
	require.Error(t, err)
	_, err = app.FindRecordById(col.Id, record.Id)
	require.NoError(t, err)
	status = http.StatusNoContent
	res, err := remove(record.Id)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.Code)
	require.JSONEq(t, `{"removed":"`+record.Id+`"}`, res.Body.String())
	_, err = app.FindRecordById(col.Id, record.Id)
	require.Error(t, err)
}
