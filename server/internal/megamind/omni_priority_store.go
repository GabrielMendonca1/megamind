package megamind

import (
	"encoding/json"
	"reflect"
	"sort"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

type omniPriorityEvent struct {
	ID              string                `json:"id"`
	Project         string                `json:"project"`
	Kind            string                `json:"kind"`
	Title           *string               `json:"title"`
	Percent         *int                  `json:"percent"`
	Done            int                   `json:"done"`
	Total           int                   `json:"total"`
	BlockedBy       []omniPriorityBlocked `json:"blocked_by"`
	At              string                `json:"at"`
	PreviousTitle   *string               `json:"previous_title"`
	DurationSeconds float64               `json:"duration_seconds"`
}

// Task text + blocker identify a blockage; moving lines isn't a new blockage.
func omniPriorityBlockDiff(a, b []omniPriorityBlocked) []omniPriorityBlocked {
	out := []omniPriorityBlocked{}
	for _, x := range a {
		found := false
		for _, y := range b {
			if x.Text == y.Text && x.BlockedBy == y.BlockedBy {
				found = true
				break
			}
		}
		if !found {
			out = append(out, x)
		}
	}
	return out
}
func omniDiffPriority(old omniPriority, next *omniPriority, now time.Time) []omniPriorityEvent {
	events := []omniPriorityEvent{}
	stamp := now.UTC().Format(time.RFC3339Nano)
	next.StartedAt = old.StartedAt
	add := func(kind string, blocks []omniPriorityBlocked) {
		events = append(events, omniPriorityEvent{Kind: kind, Title: next.Title, Percent: next.Percent, Done: next.Done, Total: next.Total, BlockedBy: blocks, At: stamp})
	}
	titleChanged := !reflect.DeepEqual(old.Title, next.Title)
	if titleChanged {
		kind := "changed"
		if old.Title == nil {
			kind = "started"
		}
		add(kind, []omniPriorityBlocked{})
		e := &events[len(events)-1]
		e.PreviousTitle = old.Title
		if kind == "changed" && old.StartedAt != nil {
			if start, err := time.Parse(time.RFC3339Nano, *old.StartedAt); err == nil {
				e.DurationSeconds = max(0, now.Sub(start).Seconds())
			}
		}
		next.StartedAt = &stamp
	}
	if next.Total > 0 && next.Done == next.Total && (titleChanged || old.Total == 0 || old.Done != old.Total) {
		add("completed", []omniPriorityBlocked{})
	}
	if removed := omniPriorityBlockDiff(old.Blocked, next.Blocked); len(removed) > 0 {
		add("unblocked", removed)
		if titleChanged {
			e := &events[len(events)-1]
			e.Title, e.Percent, e.Done, e.Total = old.Title, old.Percent, old.Done, old.Total
		}
	}
	if added := omniPriorityBlockDiff(next.Blocked, old.Blocked); len(added) > 0 {
		add("blocked", added)
	}
	return events
}

// Context, snapshot and history commit together. Re-read inside the transaction
// so a retry cannot append events against a stale snapshot.
func omniSavePriorityContext(app core.App, id string, result omniProjectContext, now time.Time) error {
	return app.RunInTransaction(func(tx core.App) error {
		p, err := tx.FindRecordById("mm_projects", id)
		if err != nil {
			return err
		}
		var old omniPriority
		if err = p.UnmarshalJSONField("priority_state", &old); err != nil {
			return err
		}
		next := omniParsePriorities(result.Status)
		events := omniDiffPriority(old, &next, now)
		changed := p.GetString("status_md") != result.Status || p.GetString("agents_md") != result.Agents || p.GetString("context_repo") != result.Repo || p.GetString("context_error") != "" || !reflect.DeepEqual(old, next)
		if !changed && !omniContextStampStale(p, now) {
			return nil
		}
		p.Set("status_md", result.Status)
		p.Set("agents_md", result.Agents)
		p.Set("context_repo", result.Repo)
		p.Set("context_error", "")
		p.Set("context_synced_at", now)
		p.Set("priority_state", next)
		if err = tx.Save(p); err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		c, err := tx.FindCollectionByNameOrId("mm_priority_events")
		if err != nil {
			return err
		}
		for _, e := range events {
			e.Project = p.GetString("key")
			r := core.NewRecord(c)
			raw, err := json.Marshal(e)
			if err != nil {
				return err
			}
			fields := map[string]any{}
			if err = json.Unmarshal(raw, &fields); err != nil {
				return err
			}
			delete(fields, "id")
			for k, v := range fields {
				r.Set(k, v)
			}
			if err = tx.Save(r); err != nil {
				return err
			}
		}
		return nil
	})
}

type omniPriorityProject struct {
	omniPriority
	ProjectID    string              `json:"project_id"`
	Name         string              `json:"name"`
	RepoKey      string              `json:"repo_key"`
	SyncedAt     *string             `json:"synced_at"`
	Hours7dTotal float64             `json:"hours_7d_total"`
	RecentEvents []omniPriorityEvent `json:"recent_events"`
}

func omniPrioritiesList(app core.App) (any, *omniFailure) {
	projects, err := app.FindAllRecords("mm_projects")
	if err != nil {
		return nil, omniFail("upstream_unavailable")
	}
	hours := map[string]float64{}
	if _, err = app.FindCollectionByNameOrId("mm_time_entries"); err == nil {
		now := time.Now().UTC()
		entries, e := app.FindAllRecords("mm_time_entries", dbx.NewExp("date >= {:since} AND date <= {:today}", dbx.Params{"since": now.AddDate(0, 0, -6).Format("2006-01-02"), "today": now.Format("2006-01-02")}))
		if e != nil {
			return nil, omniFail("upstream_unavailable")
		}
		for _, r := range entries {
			hours[r.GetString("project")] += r.GetFloat("seconds") / 3600
		}
	}
	out := make([]omniPriorityProject, 0, len(projects))
	for _, r := range projects {
		p := omniPriorityProject{omniPriority: omniParsePriorities(r.GetString("status_md")), ProjectID: r.GetString("key"), Name: r.GetString("title"), RepoKey: r.GetString("context_repo"), Hours7dTotal: hours[r.GetString("key")], RecentEvents: []omniPriorityEvent{}}
		var state omniPriority
		if err = r.UnmarshalJSONField("priority_state", &state); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		p.StartedAt = state.StartedAt
		if stamp := r.GetDateTime("context_synced_at"); !stamp.IsZero() {
			s := stamp.Time().UTC().Format(time.RFC3339Nano)
			p.SyncedAt = &s
		}
		records, e := app.FindRecordsByFilter("mm_priority_events", "project = {:project}", "-at,-created,-id", 5, 0, dbx.Params{"project": p.ProjectID})
		if e != nil {
			return nil, omniFail("upstream_unavailable")
		}
		for _, event := range records {
			raw, e := json.Marshal(event)
			if e != nil {
				return nil, omniFail("upstream_unavailable")
			}
			var v omniPriorityEvent
			if json.Unmarshal(raw, &v) != nil {
				return nil, omniFail("upstream_unavailable")
			}
			v.At = event.GetDateTime("at").Time().UTC().Format(time.RFC3339Nano)
			p.RecentEvents = append(p.RecentEvents, v)
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (len(a.Blocked) > 0) != (len(b.Blocked) > 0) {
			return len(a.Blocked) > 0
		}
		if (a.Percent == nil) != (b.Percent == nil) {
			return a.Percent != nil
		}
		if a.Percent != nil && *a.Percent != *b.Percent {
			return *a.Percent < *b.Percent
		}
		return a.ProjectID < b.ProjectID
	})
	return map[string]any{"projects": out}, nil
}
