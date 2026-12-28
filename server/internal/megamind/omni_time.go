package megamind

import (
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

var omniValidTimeDays = omniList(1, 400, func(v any) bool {
	day, _ := v.(map[string]any)
	for key, value := range day {
		switch key {
		case "date":
		case "seconds":
			if seconds, ok := value.(float64); !ok || math.IsNaN(seconds) || seconds < 0 || seconds > 86400 {
				return false
			}
		case "project_id":
			if !omniArgID(value) {
				return false
			}
		case "repo_key":
			if !omniMatch(omniRepoKey)(value) {
				return false
			}
		default:
			return false
		}
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	date, err := time.Parse(time.DateOnly, omniArgString(day, "date"))
	return err == nil && !date.After(today) && !date.Before(today.AddDate(0, 0, -89)) &&
		day["seconds"] != nil && (day["project_id"] != nil || day["repo_key"] != nil)
})

// The entire batch commits or rolls back with the call; values are never added.
func omniToolTimeReport(s omniScope, args map[string]any) (any, *omniFailure) {
	days := args["days"].([]any)
	var projects []*core.Record
	if err := s.app.RecordQuery("mm_projects").Select("id", "key", "repos").All(&projects); err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	// Index the snapshot once for the whole batch. As in a linear search,
	// the first matching project owns a repeated repository key.
	byRepo := map[string]string{}
	known := map[string]bool{}
	for _, p := range projects {
		key := p.GetString("key")
		known[key] = true
		for _, repo := range omniStringList(p, "repos") {
			if _, seen := byRepo[repo]; !seen {
				byRepo[repo] = key
			}
		}
	}
	ownerName := omniOwnerName(s.user)
	seen := map[string]bool{}
	for _, value := range days {
		day := value.(map[string]any)
		project, repo := omniArgString(day, "project_id"), omniArgString(day, "repo_key")
		resolved := project
		if repo != "" {
			resolved = byRepo[repo]
		}
		if !known[resolved] || resolved == "" {
			return nil, omniFail("not_found")
		}
		date := omniArgString(day, "date")
		key := resolved + "/" + date
		if project != "" && project != resolved || seen[key] {
			return nil, omniFail("invalid_request")
		}
		seen[key] = true
		r, err := s.app.FindFirstRecordByFilter("mm_time_entries", "owner = {:u} && device = {:d} && project = {:p} && date = {:date}", dbx.Params{"u": s.user.Id, "d": s.device.Id, "p": resolved, "date": date})
		if errors.Is(err, sql.ErrNoRows) {
			r, err = newRecord(s.app, "mm_time_entries")
		} else if err == nil && r.GetFloat("seconds") == day["seconds"].(float64) && r.GetString("owner_name") == ownerName {
			continue
		}
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		r.Set("owner", s.user.Id)
		r.Set("device", s.device.Id)
		r.Set("owner_name", ownerName)
		r.Set("project", resolved)
		r.Set("date", date)
		r.Set("seconds", day["seconds"])
		if s.app.Save(r) != nil {
			return nil, omniFail("upstream_unavailable")
		}
	}
	return map[string]any{"reported": len(days)}, nil
}
