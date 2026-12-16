package megamind

import (
	"sort"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// The v6 core: hello / who / send / read / reply / bye. Every one of them is
// the v5 rule reached through one address and one vocabulary; the v5 tools stay
// exactly as they were for the clients that still call them.

// omniProjectPriority is what `hello` hands back so the agent does not have to
// ask for the priority separately. Missing project, or a project whose STATUS.md
// declares no priority, answers false: the response omits the field instead of
// carrying an empty one.
func omniProjectPriority(app core.App, projectID string) (map[string]any, bool) {
	if projectID == "" {
		return nil, false
	}
	project, err := app.FindFirstRecordByFilter("mm_projects", "key = {:k}", dbx.Params{"k": projectID})
	if err != nil {
		return nil, false
	}
	parsed := omniParsePriorities(project.GetString("status_md"))
	if parsed.Title == nil || *parsed.Title == "" {
		return nil, false
	}
	out := map[string]any{"title": *parsed.Title, "done": parsed.Done, "total": parsed.Total}
	if len(parsed.Queue) > 0 {
		out["next"] = parsed.Queue[0].Title
	}
	if len(parsed.Blocked) > 0 {
		blocked := make([]string, 0, len(parsed.Blocked))
		for _, item := range parsed.Blocked {
			text := item.Text
			if item.BlockedBy != "" {
				text += " — " + item.BlockedBy
			}
			blocked = append(blocked, text)
		}
		out["blocked"] = blocked
	}
	return out, true
}

// hello: register_agent plus the two things the agent would otherwise have to
// go and fetch — who it is, and what the project is working on.
func omniToolHello(s omniScope, args map[string]any) (any, *omniFailure) {
	_, activeSet := args["active_task"]
	if args["follow"] != nil || activeSet {
		if !omniCollab(s.app) {
			return nil, omniFail("invalid_request")
		}
		if activeSet && args["active_task"] != nil && !omniArgRecordID(args["active_task"]) {
			return nil, omniFail("invalid_request")
		}
	}

	var session any
	if (args["features"] != nil || args["mapped_projects"] != nil) && omniArgString(args, "harness") != "desktop" {
		return nil, omniFail("invalid_request")
	}
	if spawn := omniArgString(args, "spawn_command"); spawn != "" {
		if !directoryInboxOpenEnabled() || args["open_command_id"] != nil || args["harness"] != "pi" || args["agent_protocol"] != "v7" || args["hidden"] == true {
			return nil, omniFail("invalid_request")
		}
		err := s.app.RunInTransaction(func(tx core.App) error {
			scoped := s
			scoped.app = tx
			if f := directoryLinkSpawn(scoped, spawn, args); f != nil {
				return f
			}
			var f *omniFailure
			session, f = omniToolRegisterAgent(scoped, args)
			if f != nil {
				return f
			}
			return nil
		})
		if err != nil {
			return nil, omniCommandError(err)
		}
	} else if id := omniArgString(args, "open_command_id"); id != "" {
		err := s.app.RunInTransaction(func(tx core.App) error {
			scoped := s
			scoped.app = tx
			var f *omniFailure
			session, f = omniToolRegisterAgent(scoped, args)
			if f != nil {
				return f
			}
			if f := omniLinkOpen(scoped, id, omniArgString(args, "session_id")); f != nil {
				return f
			}
			return nil
		})
		if err != nil {
			return nil, omniCommandError(err)
		}
	} else {
		var f *omniFailure
		session, f = omniToolRegisterAgent(s, args)
		if f != nil {
			return nil, f
		}
	}
	if item, ok := session.(map[string]any); ok {
		if origin := omniOpenOrigin(s.app, s.user.Id, omniArgString(args, "session_id")); origin != "" {
			item["origin_session_id"] = origin
		}
	}
	out := map[string]any{"session": session, "features": omniFeatures(s.app),
		"you": map[string]any{"handle": omniChatHandleOf(s.app, s.user), "name": omniOwnerName(s.user)}}
	if args["follow"] != nil {
		followed, f := omniV7Follow(s, args["follow"])
		if f != nil {
			return nil, f
		}
		out["follow"] = followed.(map[string]any)["follow"]
	}

	if omniArgReadKinds(args["kinds"]) {
		out["kinds"] = []string{"channel"}
	}
	if priority, ok := omniProjectPriority(s.app, omniArgString(args, "project_id")); ok {
		out["priority"] = priority
	}
	return out, nil
}

// who: people first, their sessions underneath. The desktop presence is not a
// session here — it only says the person has the app open.
func omniToolWho(s omniScope, args map[string]any) (any, *omniFailure) {
	now := time.Now()
	project := omniArgString(args, "project_id")
	directory := omniChatDirectoryUsers(s.app)
	handles := omniChatHandleIndex(directory)
	sessionsByOwner := omniRecentSessionsByOwner(s.app, now)
	deviceLabels := omniPreloadDeviceLabels(s.app, sessionsByOwner)
	orgAccess := omniOrgAccessMap(s.app)
	collab := omniCollab(s.app)
	people := []map[string]any{}
	for _, user := range directory {
		name := omniOwnerName(user)
		if name == "" {
			name = handles[user.Id]
		}
		sessions := []map[string]any{}
		appOnline := false
		for _, agent := range sessionsByOwner[user.Id] {
			if agent.GetBool("hidden") && user.Id != s.user.Id || omniImplicit(agent) {
				continue
			}
			if omniChatIsDesktop(agent) {
				appOnline = appOnline || now.Sub(agent.GetDateTime("last_seen").Time()) <= omniActiveWindow
				continue
			}
			if project != "" && agent.GetString("project") != project {
				continue
			}
			deviceID := agent.GetString("device")
			entry := map[string]any{
				"session_id": agent.GetString("session_id"), "label": agent.GetString("label"),
				"project_id": agent.GetString("project"), "harness": agent.GetString("harness"),
				"note": agent.GetString("note"), "branch": agent.GetString("branch"),
				"cwd": agent.GetString("cwd"), "status_since": omniStatusSince(agent),
				"status":        omniSessionStatus(agent, now),
				"last_seen":     omniStamp(agent.GetDateTime("last_seen").Time()),
				"last_input_at": omniNullableStamp(agent.GetDateTime("last_input_at").Time()),
				"device_id":     deviceID, "device_label": omniSessionDeviceLabel(s.app, deviceLabels, deviceID),
				"same_device": deviceID == s.device.Id,
			}
			omniForViewer(entry, agent, s.user.Id)
			if collab {
				if task := agent.GetString("active_task"); task != "" {
					entry["active_task"] = task
				}
			}
			sessions = append(sessions, entry)
		}
		role := "unknown"
		if access := orgAccess[user.Id]; access != nil && strings.EqualFold(access.GetString("github_login"), user.GetString("github_login")) {
			role = access.GetString("org_role")
		}
		people = append(people, map[string]any{"handle": handles[user.Id], "name": name, "org_role": role,
			"app_online": appOnline, "sessions": sessions})
	}
	sort.SliceStable(people, func(i, j int) bool { return people[i]["handle"].(string) < people[j]["handle"].(string) })
	result := map[string]any{"people": people}
	if project != "" {
		result["org"] = githubOrg()
		result["maintainers"] = omniOrgMaintainers(s.app, omniAuthorityRepos(s.app, args, nil), "")
		if access := orgAccess[s.user.Id]; access != nil && access.GetString("error") != "" {
			result["org_sync_error"] = access.GetString("error")
		}
	}
	return result, nil
}

// reply: the same transition machine as request_update, under the name the
// agent sees.
func omniToolReply(s omniScope, args map[string]any) (any, *omniFailure) {
	return omniToolRequestUpdate(s, args)
}

// bye: the handoff of v5, and the session leaves `who` immediately instead of
// lingering for the rest of the presence window.
func omniToolBye(s omniScope, args map[string]any) (any, *omniFailure) {
	if f := omniV7Scan(args, nil); f != nil {
		return nil, f
	}
	if a, f := omniSession(s, omniArgString(args, "session_id")); f == nil && a.GetBool("hidden") {
		if err := s.app.RunInTransaction(func(tx core.App) error {
			return omniMarkSessionClosed(tx, a, time.Now())
		}); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
		return map[string]any{"id": a.Id}, nil
	}
	result, f := omniToolHandoff(s, args)
	if f != nil {
		return nil, f
	}
	if agent, err := s.app.FindFirstRecordByFilter("mm_agents", "session_id = {:s}",
		dbx.Params{"s": omniArgString(args, "session_id")}); err == nil {
		if err := s.app.RunInTransaction(func(tx core.App) error {
			now := time.Now()
			wasClosed := agent.GetBool("closed")
			if err := omniMarkSessionClosed(tx, agent, now); err != nil {
				return err
			}
			if wasClosed {
				return nil
			}
			return omniReleaseTaskClaims(tx, agent.GetString("session_id"), now)
		}); err != nil {
			return nil, omniFail("upstream_unavailable")
		}
	}
	item, _ := result.(map[string]any)
	return map[string]any{"id": item["id"]}, nil
}
