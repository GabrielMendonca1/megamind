package integrations

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const vercelID = "vercel"
const vercelAPIBase = "https://api.vercel.com"

func init() {
	Register(NewVercelProvider())
}

type VercelProvider struct {
	client *http.Client
}

func NewVercelProvider() *VercelProvider {
	return &VercelProvider{client: &http.Client{Timeout: 20 * time.Second}}
}

func (v *VercelProvider) ID() string { return vercelID }

func (v *VercelProvider) Title() string { return "Vercel" }

func (v *VercelProvider) Summary(ctx context.Context, creds Creds) (Summary, error) {
	s := Summary{Provider: v.ID(), Title: v.Title()}
	if creds.Token == "" {
		return s, nil
	}
	s.Configured = true

	projects, err := v.fetchProjects(ctx, creds)
	if err != nil {
		return s, err
	}
	deploys, err := v.fetchDeployments(ctx, creds)
	if err != nil {
		return s, err
	}

	series, recent := vercelDailySeries(deploys)
	s.Cards = []Card{
		{Key: "projects", Group: "Vercel", Label: "Projects", Value: formatCount(uint64(len(projects)))},
		{Key: "deployments", Group: "Vercel", Label: "Deployments", Value: formatCount(uint64(recent)), Hint: "last 7 days", Series: series},
	}

	items := make([]ListItem, 0, 6)
	for i, d := range deploys {
		if i >= 6 {
			break
		}
		items = append(items, ListItem{Label: d.Name, Value: d.State, Hint: vercelAge(d.Created)})
	}
	if len(items) > 0 {
		s.Lists = []List{{Key: "deployments", Title: "Recent deployments", Items: items}}
	}
	return s, nil
}

type vercelProject struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type vercelDeployment struct {
	UID     string `json:"uid"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Created int64  `json:"created"`
}

func (v *VercelProvider) fetchProjects(ctx context.Context, creds Creds) ([]vercelProject, error) {
	var out struct {
		Projects []vercelProject `json:"projects"`
	}
	if err := v.get(ctx, creds, "/v9/projects?limit=100", &out); err != nil {
		return nil, err
	}
	return out.Projects, nil
}

func (v *VercelProvider) fetchDeployments(ctx context.Context, creds Creds) ([]vercelDeployment, error) {
	var out struct {
		Deployments []vercelDeployment `json:"deployments"`
	}
	if err := v.get(ctx, creds, "/v6/deployments?limit=100", &out); err != nil {
		return nil, err
	}
	return out.Deployments, nil
}

func (v *VercelProvider) get(ctx context.Context, creds Creds, path string, out any) error {
	u := vercelAPIBase + path
	if creds.Extra != "" {
		sep := "&"
		if !strings.Contains(path, "?") {
			sep = "?"
		}
		u += sep + "teamId=" + url.QueryEscape(creds.Extra)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+creds.Token)
	resp, err := v.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("vercel: API returned status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func vercelDailySeries(deploys []vercelDeployment) ([]float64, int) {
	now := time.Now().UTC()
	buckets := make([]float64, 7)
	recent := 0
	for _, d := range deploys {
		t := time.UnixMilli(d.Created).UTC()
		days := int(now.Sub(t).Hours() / 24)
		if days >= 0 && days < 7 {
			buckets[6-days]++
			recent++
		}
	}
	return buckets, recent
}

func vercelAge(createdMs int64) string {
	d := time.Since(time.UnixMilli(createdMs))
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
