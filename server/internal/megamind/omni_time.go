package megamind

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/pocketbase/dbx"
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
	date, err := time.Parse("2006-01-02", omniArgString(day, "date"))
	return err == nil && !date.After(today) && !date.Before(today.AddDate(0, 0, -89)) &&
		day["seconds"] != nil && (day["project_id"] != nil || day["repo_key"] != nil)
})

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
