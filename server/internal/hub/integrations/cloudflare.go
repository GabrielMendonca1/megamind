package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const cloudflareID = "cloudflare"
const cloudflareAPIBase = "https://api.cloudflare.com/client/v4"
const cloudflareGraphQLEndpoint = cloudflareAPIBase + "/graphql"
const cloudflareTimeout = 25 * time.Second
const cloudflareMaxZones = 24

func init() {
	Register(NewCloudflareProvider())
}

type CloudflareProvider struct {
	client *http.Client
}

func NewCloudflareProvider() *CloudflareProvider {
	return &CloudflareProvider{client: &http.Client{Timeout: cloudflareTimeout}}
}

func (c *CloudflareProvider) ID() string { return cloudflareID }

func (c *CloudflareProvider) Title() string { return "Cloudflare" }

func (c *CloudflareProvider) Summary(ctx context.Context, creds Creds) (Summary, error) {
	s := Summary{Provider: c.ID(), Title: c.Title()}
	if creds.Token == "" || creds.Extra == "" {
		return s, nil
	}
	s.Configured = true

	days, err := c.fetchAccountSeries(ctx, creds.Token, creds.Extra)
	if err != nil {
		return s, err
	}
	s.Cards = cloudflareCards(days)

	if zones, err := c.fetchZones(ctx, creds.Token); err == nil && len(zones) > 0 {
		s.Lists = []List{c.domainsList(ctx, creds.Token, zones)}
	}
	return s, nil
}

type cfDayPoint struct {
	Requests       uint64
	CachedRequests uint64
	Bytes          uint64
	Threats        uint64
}

func cfDateRange() (string, string) {
	now := time.Now().UTC()
	return now.AddDate(0, 0, -7).Format("2006-01-02"), now.Format("2006-01-02")
}

const cfAccountSeriesQuery = `query($tag:string!,$s:string!,$u:string!){viewer{accounts(filter:{accountTag:$tag}){httpRequests1dGroups(limit:8,orderBy:[date_ASC],filter:{date_geq:$s,date_leq:$u}){dimensions{date}sum{requests cachedRequests bytes threats}}}}}`

func (c *CloudflareProvider) fetchAccountSeries(ctx context.Context, token, accountID string) ([]cfDayPoint, error) {
	var out struct {
		Viewer struct {
			Accounts []struct {
				Groups []struct {
					Sum struct {
						Requests       uint64 `json:"requests"`
						CachedRequests uint64 `json:"cachedRequests"`
						Bytes          uint64 `json:"bytes"`
						Threats        uint64 `json:"threats"`
					} `json:"sum"`
				} `json:"httpRequests1dGroups"`
			} `json:"accounts"`
		} `json:"viewer"`
	}
	s, u := cfDateRange()
	if err := c.graphql(ctx, token, cfAccountSeriesQuery, map[string]string{"tag": accountID, "s": s, "u": u}, &out); err != nil {
		return nil, err
	}
	if len(out.Viewer.Accounts) == 0 {
		return nil, nil
	}
	days := make([]cfDayPoint, 0, len(out.Viewer.Accounts[0].Groups))
	for _, g := range out.Viewer.Accounts[0].Groups {
		days = append(days, cfDayPoint{Requests: g.Sum.Requests, CachedRequests: g.Sum.CachedRequests, Bytes: g.Sum.Bytes, Threats: g.Sum.Threats})
	}
	return days, nil
}

func cloudflareCards(days []cfDayPoint) []Card {
	reqSeries := make([]float64, len(days))
	byteSeries := make([]float64, len(days))
	cacheSeries := make([]float64, len(days))
	threatSeries := make([]float64, len(days))
	var totReq, totCached, totBytes, totThreats uint64
	for i, d := range days {
		reqSeries[i] = float64(d.Requests)
		byteSeries[i] = float64(d.Bytes)
		if d.Requests > 0 {
			cacheSeries[i] = float64(d.CachedRequests) / float64(d.Requests) * 100
		}
		threatSeries[i] = float64(d.Threats)
		totReq += d.Requests
		totCached += d.CachedRequests
		totBytes += d.Bytes
		totThreats += d.Threats
	}
	cacheRate := 0.0
	if totReq > 0 {
		cacheRate = float64(totCached) / float64(totReq) * 100
	}
	reqDelta, reqDir := dayDelta(reqSeries)
	byteDelta, byteDir := dayDelta(byteSeries)
	return []Card{
		{Key: "requests", Group: "Traffic", Label: "Requests", Value: formatCount(totReq), Hint: "last 7 days", Series: reqSeries, Delta: reqDelta, DeltaDir: reqDir},
		{Key: "bandwidth", Group: "Traffic", Label: "Bandwidth", Value: formatBytes(totBytes), Hint: "last 7 days", Series: byteSeries, Delta: byteDelta, DeltaDir: byteDir},
		{Key: "cache", Group: "Traffic", Label: "Cache rate", Value: fmt.Sprintf("%.1f%%", cacheRate), Hint: "last 7 days", Series: cacheSeries},
		{Key: "threats", Group: "Security", Label: "Threats", Value: formatCount(totThreats), Hint: "last 7 days", Series: threatSeries},
	}
}

func dayDelta(series []float64) (string, string) {
	if len(series) < 3 {
		return "", ""
	}
	prev, cur := series[len(series)-3], series[len(series)-2]
	if prev == 0 {
		return "", ""
	}
	pct := (cur - prev) / prev * 100
	dir := ""
	if cur > prev {
		dir = "up"
	} else if cur < prev {
		dir = "down"
	}
	sign := ""
	if pct > 0 {
		sign = "+"
	}
	return fmt.Sprintf("%s%.0f%%", sign, pct), dir
}

type cfZone struct {
	ID     string
	Name   string
	Status string
}

func (c *CloudflareProvider) fetchZones(ctx context.Context, token string) ([]cfZone, error) {
	var out struct {
		Result []struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"result"`
	}
	if err := c.rest(ctx, token, "/zones?per_page=50", &out); err != nil {
		return nil, err
	}
	zones := make([]cfZone, 0, len(out.Result))
	for _, z := range out.Result {
		zones = append(zones, cfZone{ID: z.ID, Name: z.Name, Status: z.Status})
	}
	return zones, nil
}

const cfZoneSeriesQuery = `query($tag:string!,$s:string!,$u:string!){viewer{zones(filter:{zoneTag:$tag}){httpRequests1dGroups(limit:8,orderBy:[date_ASC],filter:{date_geq:$s,date_leq:$u}){dimensions{date}sum{requests}}}}}`

func (c *CloudflareProvider) domainsList(ctx context.Context, token string, zones []cfZone) List {
	if len(zones) > cloudflareMaxZones {
		zones = zones[:cloudflareMaxZones]
	}
	s, u := cfDateRange()
	items := make([]ListItem, 0, len(zones))
	for _, z := range zones {
		var out struct {
			Viewer struct {
				Zones []struct {
					Groups []struct {
						Sum struct {
							Requests uint64 `json:"requests"`
						} `json:"sum"`
					} `json:"httpRequests1dGroups"`
				} `json:"zones"`
			} `json:"viewer"`
		}
		series := []float64{}
		var total uint64
		if err := c.graphql(ctx, token, cfZoneSeriesQuery, map[string]string{"tag": z.ID, "s": s, "u": u}, &out); err == nil && len(out.Viewer.Zones) > 0 {
			for _, g := range out.Viewer.Zones[0].Groups {
				series = append(series, float64(g.Sum.Requests))
				total += g.Sum.Requests
			}
		}
		items = append(items, ListItem{Label: z.Name, Value: formatCount(total), Hint: z.Status, Series: series})
	}
	return List{Key: "domains", Title: "Domains", Items: items}
}

func (c *CloudflareProvider) graphql(ctx context.Context, token, query string, vars map[string]string, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cloudflareGraphQLEndpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("cloudflare: analytics API returned status %d", resp.StatusCode)
	}

	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return err
	}
	if len(env.Errors) > 0 {
		return fmt.Errorf("cloudflare: %s", env.Errors[0].Message)
	}
	if out != nil {
		return json.Unmarshal(env.Data, out)
	}
	return nil
}

func (c *CloudflareProvider) rest(ctx context.Context, token, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cloudflareAPIBase+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("cloudflare: API returned status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func formatCount(n uint64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.1fB", float64(n)/1_000_000_000)
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func formatBytes(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
