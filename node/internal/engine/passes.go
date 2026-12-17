package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"time"

	"megamind/node/internal/agentfiles"
	"megamind/node/internal/remote"
	"megamind/node/internal/vault"
)

func passKey(slug string) string { return "pass:" + slug }

// IsGuestPass reports whether slug refers to an active Space Pass on this machine.
func (e *Engine) IsGuestPass(slug string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.st.Passes[slug]
	return p != nil && e.opt.Now().Before(p.ExpiresAt)
}

func (e *Engine) uniquePassSlugLocked(base string) string {
	base = strings.ToLower(strings.TrimSpace(base))
	var clean strings.Builder
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			clean.WriteRune(r)
		}
	}
	candidate := strings.Trim(clean.String(), "-")
	if candidate == "" || !agentfiles.ValidSlug(candidate) {
		candidate = "guest"
	}
	taken := func(s string) bool {
		if _, ok := e.st.Passes[s]; ok {
			return true
		}
		for _, a := range e.st.Accounts {
			if _, ok := a.company(s); ok {
				return true
			}
			if _, ok := a.Devices[s]; ok {
				return true
			}
		}
		return false
	}
	if !taken(candidate) {
		return candidate
	}
	guestBase := candidate + "-guest"
	if !taken(guestBase) {
		return guestBase
	}
	for i := 2; i < 1000; i++ {
		next := fmt.Sprintf("%s-%d", guestBase, i)
		if !taken(next) {
			return next
		}
	}
	return fmt.Sprintf("%s-%d", guestBase, e.opt.Now().Unix())
}

// parseSpacePassJoinURL splits an exchange URL ("https://hub/api/slug/person/passes/exchange?token=...")
// into its exchange POST endpoint and the single-use invite token.
func parseSpacePassJoinURL(raw string) (exchangeURL, inviteToken string, err error) {
	u, err := remote.SafeHTTPS(strings.TrimSpace(raw))
	if err != nil {
		return "", "", fmt.Errorf("invalid space pass URL: %w", err)
	}
	token := strings.TrimSpace(u.Query().Get("token"))
	if token == "" {
		return "", "", errors.New("space pass URL is missing token parameter")
	}
	if !strings.HasSuffix(u.Path, "/person/passes/exchange") {
		return "", "", errors.New("space pass URL must point to /person/passes/exchange")
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), token, nil
}

// JoinSpacePass exchanges a single-use Space Pass invite link for a Space-scoped
// guest bearer stored in the OS vault, and registers it with a guaranteed unique
// local slug so it appears cleanly in /v1/companies without colliding with any
// existing organization across sites.
func (e *Engine) JoinSpacePass(ctx context.Context, joinURL, deviceLabel string) (CompanyView, error) {
	exchangeURL, inviteToken, err := parseSpacePassJoinURL(joinURL)
	if err != nil {
		return CompanyView{}, err
	}
	if strings.TrimSpace(deviceLabel) == "" {
		deviceLabel = deviceLabelForOS(e.opt.Hostname)
	}
	body, _ := json.Marshal(map[string]string{
		"invite_token": inviteToken,
		"device_label": deviceLabel,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, exchangeURL, bytes.NewReader(body))
	if err != nil {
		return CompanyView{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := *e.hub.HTTP
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return CompanyView{}, fmt.Errorf("exchange failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return CompanyView{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return CompanyView{}, fmt.Errorf("hub rejected space pass exchange (HTTP %d)", resp.StatusCode)
	}
	var out struct {
		PassID      string `json:"pass_id"`
		Bearer      string `json:"bearer"`
		Role        string `json:"role"`
		CompanySlug string `json:"company_slug"`
		CompanyName string `json:"company_name"`
		HubOrigin   string `json:"hub_origin"`
		APIPrefix   string `json:"api_prefix"`
		SpaceID     string `json:"space_id"`
		SpaceName   string `json:"space_name"`
		GuestName   string `json:"guest_name"`
		ExpiresAt   string `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return CompanyView{}, fmt.Errorf("invalid exchange response: %w", err)
	}
	if out.PassID == "" || !strings.HasPrefix(out.Bearer, "mm_pass_") || out.SpaceID == "" || out.APIPrefix == "" {
		return CompanyView{}, errors.New("incomplete space pass exchange response")
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, out.ExpiresAt)
	if err != nil {
		return CompanyView{}, fmt.Errorf("invalid expires_at: %w", err)
	}
	// Derive hub origin from the validated exchange URL if hub_origin is absent,
	// and validate both origin and api_prefix strictly.
	origin := strings.TrimRight(out.HubOrigin, "/")
	if origin == "" {
		u, _ := url.Parse(exchangeURL)
		origin = u.Scheme + "://" + u.Host
	}
	if _, err := remote.SafeHTTPS(origin); err != nil {
		return CompanyView{}, fmt.Errorf("unsafe hub origin: %w", err)
	}
	name := strings.TrimSpace(out.CompanyName)
	if name == "" {
		name = strings.ToUpper(out.CompanySlug)
	}
	if out.SpaceName != "" {
		name = name + " · " + out.SpaceName
	}

	e.op.Lock()
	defer e.op.Unlock()

	e.mu.Lock()
	localSlug := e.uniquePassSlugLocked(out.CompanySlug)
	company := remote.Company{
		Slug:      localSlug,
		Name:      name,
		MCPURL:    origin + out.APIPrefix + "/mcp",
		EventsURL: origin + out.APIPrefix + "/events",
		APIPrefix: out.APIPrefix,
		Role:      "guest",
		State:     "active",
	}
	if err := company.Validate(); err != nil {
		e.mu.Unlock()
		return CompanyView{}, err
	}
	e.mu.Unlock()

	if err := e.opt.Vault.Set(passKey(localSlug), out.Bearer); err != nil {
		return CompanyView{}, err
	}
	pass := &SpacePass{
		Slug:       localSlug,
		RemoteSlug: out.CompanySlug,
		PassID:     out.PassID,
		Name:       name,
		SpaceID:    out.SpaceID,
		SpaceName:  out.SpaceName,
		GuestName:  out.GuestName,
		Company:    company,
		ExpiresAt:  expiresAt,
		CreatedAt:  e.opt.Now(),
	}
	e.mu.Lock()
	if e.st.Passes == nil {
		e.st.Passes = map[string]*SpacePass{}
	}
	e.st.Passes[localSlug] = pass
	saveErr := e.saveLocked()
	e.mu.Unlock()
	if saveErr != nil {
		_ = e.opt.Vault.Delete(passKey(localSlug))
		return CompanyView{}, saveErr
	}
	e.Bus.Publish("status", e.Status())
	return passCompanyView(pass), nil
}

// LeaveSpacePass revokes the Space Pass on its hub (best-effort) and removes
// the local credential and catalog entry.
func (e *Engine) LeaveSpacePass(ctx context.Context, slug string) error {
	e.op.Lock()
	defer e.op.Unlock()

	e.mu.Lock()
	pass := e.st.Passes[slug]
	if pass == nil {
		e.mu.Unlock()
		return ErrSessionNotFound
	}
	apiURL := pass.Company.API() + "/person/passes/self/revoke"
	delete(e.st.Passes, slug)
	_ = e.saveLocked()
	e.mu.Unlock()

	e.stopHubProxies("pass:"+slug, slug)
	if bearer, err := e.opt.Vault.Get(passKey(slug)); err == nil && bearer != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+bearer)
			client := *e.hub.HTTP
			client.Jar = nil
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
			}
		}
	}
	_ = e.opt.Vault.Delete(passKey(slug))
	e.Bus.Publish("status", e.Status())
	return nil
}

// PruneExpiredPass removes an expired or revoked Space Pass from local state
// and the OS vault.
func (e *Engine) PruneExpiredPass(slug string) {
	e.mu.Lock()
	if _, ok := e.st.Passes[slug]; !ok {
		e.mu.Unlock()
		return
	}
	delete(e.st.Passes, slug)
	_ = e.saveLocked()
	e.mu.Unlock()
	e.stopHubProxies("pass:"+slug, slug)
	_ = e.opt.Vault.Delete(passKey(slug))
	e.Bus.Publish("status", e.Status())
}

func (e *Engine) openPassProxy(ctx context.Context, slug string) (*HubProxy, error) {
	e.mu.Lock()
	pass := e.st.Passes[slug]
	if pass == nil {
		e.mu.Unlock()
		return nil, ErrSessionNotFound
	}
	if !e.opt.Now().Before(pass.ExpiresAt) {
		e.mu.Unlock()
		e.PruneExpiredPass(slug)
		return nil, ErrSessionNotFound
	}
	company := pass.Company
	e.mu.Unlock()

	bearer, err := e.opt.Vault.Get(passKey(slug))
	if err != nil && !errors.Is(err, vault.ErrNotFound) {
		return nil, ErrVaultUnavailable
	}
	if err != nil || bearer == "" {
		return nil, ErrSessionNotFound
	}
	e.proxies.mu.Lock()
	defer e.proxies.mu.Unlock()
	e.mu.Lock()
	still := e.st.Passes[slug]
	e.mu.Unlock()
	if still == nil || !e.opt.Now().Before(still.ExpiresAt) {
		return nil, ErrSessionNotFound
	}
	ctx, cancel := context.WithCancel(ctx)
	p := &HubProxy{
		engine:  e,
		account: "pass:" + slug,
		slug:    slug,
		bearer:  bearer,
		Company: company,
		ctx:     ctx,
		cancel:  cancel,
	}
	if e.proxies.active == nil {
		e.proxies.active = make(map[*HubProxy]bool)
	}
	e.proxies.active[p] = false
	return p, nil
}

func deviceLabelForOS(hostname string) string { return deviceLabel(runtime.GOOS, hostname) }

func passCompanyView(p *SpacePass) CompanyView {
	exp := p.ExpiresAt
	return CompanyView{
		Slug:      p.Slug,
		Name:      p.Name,
		Role:      "guest",
		Origin:    p.Company.Origin(),
		APIPrefix: p.Company.APIPrefix,
		MCPURL:    p.Company.MCPURL,
		EventsURL: p.Company.EventsURL,
		Enrolled:  true,
		User:      "guest:" + p.PassID,
		DeviceID:  p.PassID,
		Features:  []string{},
		AutoOpen:  "off",
		Projects:  map[string]string{},
		ExpiresAt: &exp,
		Scope:     &CompanyScope{SpaceID: p.SpaceID, SpaceName: p.SpaceName},
	}
}
