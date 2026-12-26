package megamind

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/pocketbase/dbx"
)

func omniValidTimeDays(v any) bool {
	days, ok := v.([]any)
	if !ok || len(days) == 0 || len(days) > 400 {
		return false
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	for _, value := range days {
		day, ok := value.(map[string]any)
		if !ok {
			return false
		}
		for key := range day {
			if key != "date" && key != "seconds" && key != "project_id" && key != "repo_key" {
				return false
			}
		}
		date, err := time.Parse("2006-01-02", omniArgString(day, "date"))
		if err != nil || date.After(today) || date.Before(today.AddDate(0, 0, -89)) {
			return false
		}
		seconds, ok := day["seconds"].(float64)
		if !ok || math.IsNaN(seconds) || seconds < 0 || seconds > 86400 {
			return false
		}
		project, repo := omniArgString(day, "project_id"), omniArgString(day, "repo_key")
		if project == "" && repo == "" {
			return false
		}
		if v, exists := day["project_id"]; exists && !omniArgID(v) {
			return false
		}
		if v, exists := day["repo_key"]; exists && !omniMatch(omniRepoKey)(v) {
			return false
		}
	}
	return true
}

// The entire batch commits or rolls back with the call; values are never added.
func omniToolTimeReport(s omniScope, args map[string]any) (any, *omniFailure) {
	days := args["days"].([]any)
	projects, err := s.app.FindAllRecords("mm_projects")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	seen := map[string]bool{}
	for _, value := range days {
		day := value.(map[string]any)
		project, repo := omniArgString(day, "project_id"), omniArgString(day, "repo_key")
		resolved := ""
		for _, p := range projects {
			if repo != "" && slices.Contains(omniStringList(p, "repos"), repo) || repo == "" && p.GetString("key") == project {
				resolved = p.GetString("key")
				break
			}
		}
		if resolved == "" {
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
		} else if err == nil && r.GetFloat("seconds") == day["seconds"].(float64) && r.GetString("owner_name") == omniOwnerName(s.user) {
			continue
		}
		if err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		r.Set("owner", s.user.Id)
		r.Set("device", s.device.Id)
		r.Set("owner_name", omniOwnerName(s.user))
		r.Set("project", resolved)
		r.Set("date", date)
		r.Set("seconds", day["seconds"])
		if s.app.Save(r) != nil {
			return nil, omniFail("upstream_unavailable")
		}
	}
	return map[string]any{"reported": len(days)}, nil
}
