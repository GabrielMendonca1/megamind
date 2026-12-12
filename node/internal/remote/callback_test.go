package remote_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"megamind/node/internal/fake"
	"megamind/node/internal/remote"
)

// The loopback tab must say whether sign-in actually worked, in Portuguese,
// as an HTML page (Gabriel's 2026-12-05 screenshot: a bare text line).
func TestCallbackPageReportsOutcome(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tokenStatus int
		wantStatus  int
		want        string
	}{
		{"success", 0, http.StatusOK, "Você entrou no Megamind"},
		{"exchange fails", http.StatusBadRequest, http.StatusBadRequest, "Não foi possível entrar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := fake.New()
			defer site.Close()
			site.TokenStatus = tc.tokenStatus
			o, err := remote.NewOIDC(site.URL, site.Client())
			if err != nil {
				t.Fatal(err)
			}
			page := make(chan string, 1)
			status := make(chan int, 1)
			_, _, _ = o.SignIn(context.Background(), func(u string) error {
				go func() {
					st, body, err := site.AuthorizePage("acc_aaaaaaaaaaaaaaaaaaaa", u)
					if err != nil {
						t.Error(err)
					}
					status <- st
					page <- body
				}()
				return nil
			}, nil)
			body := <-page
			if st := <-status; st != tc.wantStatus {
				t.Fatalf("status %d, want %d", st, tc.wantStatus)
			}
			if !strings.HasPrefix(body, "text/html") || !strings.Contains(body, tc.want) {
				t.Fatalf("page %q does not contain %q as HTML", body, tc.want)
			}
		})
	}
}
