package engine

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Duet integration: the Claude Duet reaches Megamind through the broker's
// "Megamind" connector. It acts as the owner in a company only with the
// owner grant the person approves on that hub; the grant expires (90 days)
// and is renewed on the hub's consent page.

// DuetConnector is the public address of the Megamind connector.
const DuetConnector = "https://mainframe.ogtecnologia.com.br/megamind/mcp"

// ownerConsentPath is the hub's owner-consent page (server
// omniOwnerConsentPagePath), on the hub origin.
const ownerConsentPath = "/static/owner-consent"

type DuetGrant struct {
	Company   string    `json:"company"`
	Name      string    `json:"name"`
	Client    string    `json:"client,omitempty"`
	State     string    `json:"state"` // active, expiring, expired, revoked, none, unavailable
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	DaysLeft  int       `json:"days_left,omitempty"`
	RenewURL  string    `json:"renew_url"`
}

type DuetStatus struct {
	Connector string      `json:"connector"`
	Grants    []DuetGrant `json:"grants"`
}

func duetConnector() string {
	if v := strings.TrimSpace(os.Getenv("MEGAMIND_DUET_CONNECTOR")); strings.HasPrefix(v, "https://") {
		return v
	}
	return DuetConnector
}

// DuetStatus reads the owner grants of every enrolled company.
func (e *Engine) DuetStatus(ctx context.Context) DuetStatus {
	out := DuetStatus{Connector: duetConnector(), Grants: []DuetGrant{}}
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range e.Companies() {
		if !c.Enrolled || c.Role == "guest" {
			continue
		}
		wg.Go(func() {
			g := e.duetGrant(ctx, account, c)
			mu.Lock()
			out.Grants = append(out.Grants, g)
			mu.Unlock()
		})
	}
	wg.Wait()
	sort.Slice(out.Grants, func(i, j int) bool { return out.Grants[i].Company < out.Grants[j].Company })
	return out
}

func (e *Engine) duetGrant(ctx context.Context, account string, c CompanyView) DuetGrant {
	g := DuetGrant{Company: c.Slug, Name: c.Name, State: "unavailable", RenewURL: strings.TrimRight(c.Origin, "/") + ownerConsentPath}
	lease, err := e.OpenHubProxy(ctx, account, c.Slug)
	if err != nil {
		return g
	}
	defer lease.Close()
	req, err := http.NewRequest(http.MethodGet, lease.Company.API()+"/me/operator-grants", nil)
	if err != nil {
		return g
	}
	resp, err := lease.Do(req)
	if err != nil {
		return g
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return g
	}
	var page struct {
		Items []struct {
			Client  string   `json:"client_label"`
			Scopes  []string `json:"scopes"`
			Expires string   `json:"expires_at"`
			Revoked string   `json:"revoked_at"`
			Created string   `json:"created"`
		} `json:"items"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&page) != nil {
		return g
	}
	now := e.opt.Now()
	g.State = "none"
	best := time.Time{}
	for _, item := range page.Items {
		if !slices.Contains(item.Scopes, "owner") {
			continue
		}
		expires, _ := time.Parse("2006-01-02 15:04:05.000Z", item.Expires)
		state := "active"
		switch {
		case item.Revoked != "":
			state = "revoked"
		case !expires.After(now):
			state = "expired"
		case expires.Sub(now) < 14*24*time.Hour:
			state = "expiring"
		}
		// Prefer a live grant, then the latest expiry.
		live := state == "active" || state == "expiring"
		bestLive := g.State == "active" || g.State == "expiring"
		if g.State == "none" || live && !bestLive || live == bestLive && expires.After(best) {
			g.State, g.Client, g.ExpiresAt, best = state, item.Client, expires, expires
		}
	}
	if !g.ExpiresAt.IsZero() && g.ExpiresAt.After(now) {
		g.DaysLeft = int(g.ExpiresAt.Sub(now).Hours() / 24)
	}
	return g
}
