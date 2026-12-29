//go:build testing

package megamind_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/henrygd/beszel/internal/megamind"
	"github.com/pocketbase/pocketbase/core"
	"github.com/stretchr/testify/require"
)

const omniContextToken = "ghp-read-only-token"

// omniContextProject reads back the context columns of an imported project.
func omniContextProject(t *testing.T, a *omniTestAPI, key string) *core.Record {
	t.Helper()
	record, err := a.app.FindFirstRecordByFilter("mm_projects", "key = {:key}", map[string]any{"key": key})
	require.NoError(t, err)
	return record
}

// TestOmniProjectContext covers the STATUS.md/AGENTS.md mirror: no token, a
// missing file (404), a successful read, a failure that preserves the last
// valid content and the size limit.
func TestOmniProjectContext(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)

	var calls atomic.Int32
	var authorization atomic.Value
	authorization.Store("")
	// Swapped per subtest; the handler answers the GitHub contents API.
	var handler atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		authorization.Store(r.Header.Get("Authorization"))
		handler.Load().(func(http.ResponseWriter, *http.Request))(w, r)
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()

	notFound := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }
	handler.Store(notFound)

	// 1. No token configured: nothing is fetched and the reason is explicit.
	t.Setenv("OMNI_GITHUB_TOKEN", "")
	megamind.OmniStartContextPassForTest(a.app)
	require.Equal(t, int32(0), calls.Load())
	mainframe := omniContextProject(t, a, "mainframe")
	require.Equal(t, "token de leitura do GitHub não configurado", mainframe.GetString("context_error"))
	require.Empty(t, mainframe.GetString("status_md"))
	require.Equal(t, "github.com/omni-tech/infra", mainframe.GetString("context_repo"))

	// 2. Token configured: STATUS.md read, AGENTS.md absent (404 is not an error).
	t.Setenv("OMNI_GITHUB_TOKEN", omniContextToken)
	handler.Store(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/STATUS.md") {
			require.Equal(t, "application/vnd.github.raw", r.Header.Get("Accept"))
			_, _ = w.Write([]byte("# Status\n\n- [ ] tarefa aberta\n"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	megamind.OmniStartContextPassForTest(a.app)
	require.Equal(t, "Bearer "+omniContextToken, authorization.Load())
	require.Contains(t, server.URL, "127.0.0.1")
	mainframe = omniContextProject(t, a, "mainframe")
	require.Equal(t, "# Status\n\n- [ ] tarefa aberta\n", mainframe.GetString("status_md"))
	require.Empty(t, mainframe.GetString("agents_md"))
	require.Empty(t, mainframe.GetString("context_error"))
	require.NotEmpty(t, mainframe.GetString("context_synced_at"))

	// 3. Upstream failure: the last valid content survives, only the reason changes.
	handler.Store(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	megamind.OmniStartContextPassForTest(a.app)
	mainframe = omniContextProject(t, a, "mainframe")
	require.Equal(t, "# Status\n\n- [ ] tarefa aberta\n", mainframe.GetString("status_md"))
	require.Contains(t, mainframe.GetString("context_error"), "500")
	require.NotContains(t, mainframe.GetString("context_error"), omniContextToken)

	// 4. Oversized file: rejected, previous content preserved.
	handler.Store(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("a", (256<<10)+10)))
	})
	megamind.OmniStartContextPassForTest(a.app)
	mainframe = omniContextProject(t, a, "mainframe")
	require.Equal(t, "# Status\n\n- [ ] tarefa aberta\n", mainframe.GetString("status_md"))
	require.Contains(t, mainframe.GetString("context_error"), "256 KiB")

	// 5. Back to a healthy upstream: content and reason are refreshed.
	handler.Store(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/AGENTS.md") {
			_, _ = w.Write([]byte("# Agentes\n"))
			return
		}
		_, _ = w.Write([]byte("# Status 2\n"))
	})
	megamind.OmniStartContextPassForTest(a.app)
	mainframe = omniContextProject(t, a, "mainframe")
	require.Equal(t, "# Status 2\n", mainframe.GetString("status_md"))
	require.Equal(t, "# Agentes\n", mainframe.GetString("agents_md"))
	require.Empty(t, mainframe.GetString("context_error"))

	// 6. An identical pass reads GitHub again but writes nothing: neither the
	// freshness stamp nor the record's updated timestamp move. (The pass runs on
	// its own here: the cron does the same.)
	syncedAt := mainframe.GetString("context_synced_at")
	updated := mainframe.GetString("updated")
	before := calls.Load()
	megamind.OmniRunContextPassForTest(a.app)
	require.Greater(t, calls.Load(), before)
	mainframe = omniContextProject(t, a, "mainframe")
	require.Equal(t, syncedAt, mainframe.GetString("context_synced_at"))
	require.Equal(t, updated, mainframe.GetString("updated"))

	// 7. A stamp older than an hour is refreshed even when nothing changed, so
	// the web never shows the context as read long ago.
	mainframe.Set("context_synced_at", time.Now().Add(-2*time.Hour))
	require.NoError(t, a.app.Save(mainframe))
	megamind.OmniRunContextPassForTest(a.app)
	mainframe = omniContextProject(t, a, "mainframe")
	require.Greater(t, mainframe.GetDateTime("context_synced_at").Time().Unix(), time.Now().Add(-time.Minute).Unix())
	require.Equal(t, "# Status 2\n", mainframe.GetString("status_md"))
}

// A changed priority is told to every computer that listens, not only to the
// one that reads next.
func TestPriorityChangeReachesEveryComputer(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	p := newPeople(t)
	var status atomic.Value
	status.Store("## Priority: First\n- [ ] One\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(status.Load().(string)))
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()
	t.Setenv("OMNI_GITHUB_TOKEN", omniContextToken)
	megamind.OmniRunContextPassForTest(p.app)
	streams := []*syncRecorder{}
	for _, credential := range []string{p.ana, p.bob, p.eve} {
		stream, _ := p.openStream(t, credential)
		streams = append(streams, stream)
	}
	status.Store("## Priority: Second\n- [ ] Two\n")
	megamind.OmniRunContextPassForTest(p.app)
	for i, stream := range streams {
		require.Eventually(t, func() bool { return strings.Contains(stream.body(), "priority") }, 3*time.Second, 10*time.Millisecond, "computer %d heard nothing: %s", i, stream.body())
	}
}

// TestOmniProjectContextTimeout: a deadline or a cancelled pass is reported in
// plain words, not as a network fault.
func TestOmniProjectContextTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("cancelled pass must not reach GitHub")
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	failure := megamind.OmniContextFailureForTest(ctx, []string{"github.com/omni-tech/infra"}, omniContextToken)
	require.Equal(t, "tempo esgotado na leitura do contexto", failure)
}

// TestOmniProjectContextSingleFlight: the sync route answers without waiting
// for GitHub and, while a pass is running, an import does not start a second.
func TestOmniProjectContextSingleFlight(t *testing.T) {
	omniProjectsFile(t, omniProjectsSample)
	a := newOmniTestAPI(t)
	t.Setenv("OMNI_GITHUB_TOKEN", omniContextToken)
	// This test is about the detached pass, so it opts out of the inline mode.
	defer megamind.OmniSetContextPassSyncForTest(false)()

	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()

	// First sync answers immediately and leaves the pass hanging on the server;
	// the sample has two projects, so exactly two STATUS.md reads block there.
	const inflight = 2
	megamind.OmniStartContextPassForTest(a.app)
	for range inflight {
		<-started
	}
	// Second sync must not open another pass while the first one is in flight.
	megamind.OmniStartContextPassForTest(a.app)
	require.Equal(t, int32(inflight), calls.Load())
	// Let the running pass finish before the test app is torn down.
	close(release)
	require.Eventually(t, func() bool { return !megamind.OmniContextPassRunningForTest(a.app) }, 10*time.Second, 10*time.Millisecond)
}

// TestOmniProjectContextWithoutRepo: a project without a github.com repo is not
// fetched and says so, without breaking the import.
func TestOmniProjectContextWithoutRepo(t *testing.T) {
	omniProjectsFile(t, `{"version":1,"projects":[{"id":"solo","title":"Solo","repos":[]}]}`)
	a := newOmniTestAPI(t)
	t.Setenv("OMNI_GITHUB_TOKEN", omniContextToken)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("no repo: GitHub must not be called")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	defer megamind.OmniSetGitHubAPIForTest(server.URL)()

	megamind.OmniStartContextPassForTest(a.app)
	solo := omniContextProject(t, a, "solo")
	require.Equal(t, "projeto sem repositório do GitHub em projects.json", solo.GetString("context_error"))
	require.Empty(t, solo.GetString("context_repo"))
}
