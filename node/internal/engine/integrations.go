package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"megamind/node/internal/remote"
)

// Duet integration: the Claude Duet reaches Megamind through the broker's
// "Megamind" connector. Connecting it (OAuth with the owner's own login on
// each hub) is the consent: the hub records an owner grant with no expiry,
// and the Duet acts as the owner there until the owner disconnects. The
// personal area (the Megamind account) is linked on the site.

// DuetConnector is the public address of the Megamind connector.
const DuetConnector = "https://mainframe.ogtecnologia.com.br/megamind/mcp"

// DuetCompany is the Duet link with one company.
type DuetCompany struct {
	Company string `json:"company"`
	Name    string `json:"name"`
	State   string `json:"state"` // connected, not_connected, unavailable
	grants  []string
}

type DuetStatus struct {
	Connector string        `json:"connector"`
	Companies []DuetCompany `json:"companies"`
	// Account is the link of the personal area: connected, not_connected or
	// unknown (signed out, or a site without the route).
	Account string `json:"account"`
}

func duetConnector() string {
	if v := strings.TrimSpace(os.Getenv("MEGAMIND_DUET_CONNECTOR")); strings.HasPrefix(v, "https://") {
		return v
	}
	return DuetConnector
}

// DuetStatus reads the owner grants of every enrolled company and the
// account link.
func (e *Engine) DuetStatus(ctx context.Context) DuetStatus {
	out := DuetStatus{Connector: duetConnector(), Companies: []DuetCompany{}, Account: "unknown"}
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
			d := e.duetCompany(ctx, account, c)
			mu.Lock()
			out.Companies = append(out.Companies, d)
			mu.Unlock()
		})
	}
	wg.Go(func() {
		state := e.duetAccount(ctx)
		mu.Lock()
		out.Account = state
		mu.Unlock()
	})
	wg.Wait()
	sort.Slice(out.Companies, func(i, j int) bool { return out.Companies[i].Company < out.Companies[j].Company })
	return out
}

func (e *Engine) duetCompany(ctx context.Context, account string, c CompanyView) DuetCompany {
	d := DuetCompany{Company: c.Slug, Name: c.Name, State: "unavailable"}
	lease, err := e.OpenHubProxy(ctx, account, c.Slug)
	if err != nil {
		return d
	}
	defer lease.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, lease.Company.API()+"/me/operator-grants", nil)
	if err != nil {
		return d
	}
	resp, err := lease.Do(req)
	if err != nil {
		return d
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return d
	}
	var page struct {
		Items []struct {
			ID      string   `json:"id"`
			Scopes  []string `json:"scopes"`
			Revoked string   `json:"revoked_at"`
			Expires string   `json:"expires_at"`
		} `json:"items"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&page) != nil {
		return d
	}
	// Any live owner grant is the Duet: owner is only granted to a connector
	// the person authorized with their own login. Owner grants carry no
	// expiry now; a legacy dated one counts until its date.
	d.State = "not_connected"
	now := e.opt.Now()
	for _, item := range page.Items {
		expired := false
		if t, err := time.Parse("2006-01-02 15:04:05.000Z", item.Expires); err == nil {
			expired = !t.After(now)
		}
		if item.Revoked == "" && !expired && item.ID != "" && slices.Contains(item.Scopes, "owner") {
			d.State = "connected"
			d.grants = append(d.grants, item.ID)
		}
	}
	return d
}

func (e *Engine) duetAccount(ctx context.Context) string {
	t, err := e.siteTarget(ctx)
	if err != nil {
		return "unknown"
	}
	connected, err := t.site.PersonalDuet(ctx, t.access)
	switch {
	case err != nil:
		return "unknown"
	case connected:
		return "connected"
	}
	return "not_connected"
}

type siteTarget struct {
	access string
	site   *remote.Site
}

func (e *Engine) siteTarget(ctx context.Context) (siteTarget, error) {
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	if account == "" {
		return siteTarget{}, ErrSignedOut
	}
	_, site, err := e.issuer()
	if err != nil {
		return siteTarget{}, err
	}
	access, err := e.accessToken(ctx, account)
	if err != nil {
		return siteTarget{}, err
	}
	return siteTarget{access: access, site: site}, nil
}

// DuetDisconnect revokes every live owner grant (the hub drops the
// connector's link with it) and the account link, then reports the state.
func (e *Engine) DuetDisconnect(ctx context.Context) (DuetStatus, error) {
	e.mu.Lock()
	account := e.st.Active
	e.mu.Unlock()
	st := e.DuetStatus(ctx)
	var errs []error
	for _, c := range st.Companies {
		for _, id := range c.grants {
			if err := e.revokeGrant(ctx, account, c.Company, id); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", c.Name, err))
			}
		}
	}
	if st.Account != "unknown" {
		if t, err := e.siteTarget(ctx); err == nil {
			if err := t.site.PersonalDuetForget(ctx, t.access); err != nil && remote.HTTPStatus(err) != http.StatusNotFound {
				errs = append(errs, fmt.Errorf("Conta Megamind: %w", err))
			}
		}
	}
	return e.DuetStatus(ctx), errors.Join(errs...)
}

func (e *Engine) revokeGrant(ctx context.Context, account, slug, id string) error {
	lease, err := e.OpenHubProxy(ctx, account, slug)
	if err != nil {
		return err
	}
	defer lease.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, lease.Company.API()+"/me/operator-grants/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	resp, err := lease.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("hub answered %d", resp.StatusCode)
	}
	return nil
}
