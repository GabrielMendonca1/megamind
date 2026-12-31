package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"time"

	"megamind/node/internal/api"
	"megamind/node/internal/engine"
	"megamind/node/internal/paths"
	"megamind/node/internal/presence"
	"megamind/node/internal/workview"
)

func settingsPage(layout paths.Layout, account string, shared *workview.Company, company engine.CompanyView) workview.Tab {
	reach := func() (*approver, error) { // mm may have started again since the page opened
		c, err := api.Dial(layout)
		return &approver{c, account, layout, company, presence.Sign}, workTrouble(err, "")
	}
	door := workview.SettingsDoor{
		Look: func(ctx context.Context) (mine workview.Mine, err error) {
			mine.Version, mine.Signer = engine.Version, keyCode((&approver{layout: layout}).key())
			if company.Slug == "" {
				return mine, nil
			}
			a, err := reach()
			if err != nil {
				return mine, err
			}
			var all engine.HiveProjects
			if err := a.client.Do(ctx, http.MethodGet, a.path("/hive/projects"), nil, &all); err != nil {
				return mine, workTrouble(err, company.Slug)
			}
			mine.Projects.On, mine.Projects.Folder, mine.Projects.All = all.On, all.Folder, len(all.Projects)
			for _, p := range all.Projects {
				if p.Error != "" {
					mine.Projects.Failed = append(mine.Projects.Failed, p.ID+": "+p.Error)
				} else if p.Folder != "" {
					mine.Projects.Here++
				}
			}
			return mine, nil
		},
		Keep: func(ctx context.Context, on bool) error {
			a, err := reach()
			if err != nil {
				return err
			}
			return a.client.DoForAccount(ctx, a.account, http.MethodPut, a.path("/hive/projects"), map[string]bool{"on": on}, nil)
		},
		Set: func(ctx context.Context, all workview.Overview, to workview.HiveSet) error {
			a, err := reach()
			if err != nil {
				return err
			}
			return approveError(a.setHive(ctx, all, to, time.Now()))
		},
		Update: outside(layout, "Look for a newer mm", true, func(_ context.Context, _ io.Reader, out io.Writer) error {
			return runUpdate(layout, nil, out)
		}),
	}
	if runtime.GOOS == "darwin" { // only a Mac has the chip that asks
		door.Finger = outside(layout, "Approve with your fingerprint", false, func(ctx context.Context, _ io.Reader, out io.Writer) error {
			a, err := reach()
			if err != nil {
				return err
			}
			return approveError(a.setup(ctx, out, engine.OpenBrowser))
		})
	}
	return workview.Tab{Name: "Settings", Page: workview.NewSettings(shared, door)}
}

// setHive turns the hive on or changes it: the person confirms exactly these settings.
func (a *approver) setHive(ctx context.Context, all workview.Overview, to workview.HiveSet, now time.Time) error {
	key, at := a.key(), now.UTC().Format(time.RFC3339)
	if key.Blob == "" || keyCode(key) != all.ApprovalKey {
		return errNoApprovalKey
	}
	message := fmt.Sprintf("megamind hive v1\n%s\n%s\n%s\n%s\n%s\n%d\n%s", a.company.Slug, all.Device, to.Device, to.Model, to.Reviewer, to.LookMinutes, at)
	signature, err := a.sign(ctx, a.layout.State, key, "turn on the hive of "+a.company.Name+" with "+shortLine(to.Model, 60)+", checked by "+shortLine(to.Reviewer, 60), []byte(message))
	if err != nil {
		return err
	}
	return postHive(ctx, a.client, a.account, a.company, map[string]any{"set": to, "signature": signature, "time": at})
}
