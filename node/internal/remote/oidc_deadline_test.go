package remote

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"megamind/node/internal/fake"
)

type oidcTransport func(*http.Request) (*http.Response, error)

func (f oidcTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOIDCExchangeAndJWKSShareDeadlineWithBackgroundCaller(t *testing.T) {
	site := fake.New()
	defer site.Close()
	client := site.Client()
	transport := client.Transport
	tokenSeen, jwksSeen := false, false
	var tokenDeadline time.Time
	client.Transport = oidcTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/token":
			tokenSeen = true
			tokenDeadline, _ = r.Context().Deadline()
		case "/.well-known/jwks.json":
			jwksSeen = true
			deadline, _ := r.Context().Deadline()
			if !deadline.Equal(tokenDeadline) {
				return nil, errors.New("JWKS did not inherit the code exchange deadline")
			}
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(time.Second):
				return nil, errors.New("JWKS did not time out")
			}
		}
		return transport.RoundTrip(r)
	})
	o, err := NewOIDC(site.URL, client)
	if err != nil {
		t.Fatal(err)
	}
	o.exchangeTimeout = 250 * time.Millisecond
	_, _, err = o.SignIn(context.Background(), func(u string) error { go func() { _ = site.Authorize("acc_aaaaaaaaaaaaaaaaaaaa", u) }(); return nil }, nil)
	if !tokenSeen || !jwksSeen || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("token=%v jwks=%v err=%v", tokenSeen, jwksSeen, err)
	}
}

// A confirmation step that never returns (e.g. a stalled Keychain call)
// must not keep sign-in pending forever.
func TestOIDCConfirmationIsBounded(t *testing.T) {
	site := fake.New()
	defer site.Close()
	o, err := NewOIDC(site.URL, site.Client())
	if err != nil {
		t.Fatal(err)
	}
	o.ConfirmTimeout = 200 * time.Millisecond
	stuck := make(chan struct{})
	defer close(stuck)
	done := make(chan error, 1)
	go func() {
		_, _, err := o.SignIn(context.Background(), func(u string) error { go func() { _ = site.Authorize("acc_aaaaaaaaaaaaaaaaaaaa", u) }(); return nil },
			func(context.Context, string, Tokens) error { <-stuck; return nil })
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want deadline exceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SignIn stayed pending on a stuck confirmation")
	}
}

// Once the commit started, the deadline no longer abandons sign-in: SignIn
// reports the commit's real result (review 2026-12-05).
func TestOIDCCommitStartedOutlivesDeadline(t *testing.T) {
	site := fake.New()
	defer site.Close()
	o, err := NewOIDC(site.URL, site.Client())
	if err != nil {
		t.Fatal(err)
	}
	o.ConfirmTimeout = 100 * time.Millisecond
	_, _, err = o.SignIn(context.Background(), func(u string) error { go func() { _ = site.Authorize("acc_aaaaaaaaaaaaaaaaaaaa", u) }(); return nil },
		func(ctx context.Context, _ string, _ Tokens) error {
			if !BeginCommit(ctx) {
				return errors.New("commit refused before the deadline")
			}
			// lint:testclock past a deadline the test itself set
			time.Sleep(300 * time.Millisecond)
			return nil
		})
	if err != nil {
		t.Fatalf("committed sign-in reported %v", err)
	}
	// And a confirmation that reaches BeginCommit after the deadline is refused.
	refused := make(chan bool, 1)
	_, _, err = o.SignIn(context.Background(), func(u string) error { go func() { _ = site.Authorize("acc_aaaaaaaaaaaaaaaaaaaa", u) }(); return nil },
		func(ctx context.Context, _ string, _ Tokens) error {
			// lint:testclock past a deadline the test itself set
			time.Sleep(300 * time.Millisecond)
			refused <- !BeginCommit(ctx)
			return nil
		})
	if !errors.Is(err, context.DeadlineExceeded) || !<-refused {
		t.Fatalf("late commit: err=%v", err)
	}
}
