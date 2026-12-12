//go:build darwin || (linux && (amd64 || arm64))

package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOnboardRecoversReplacementRenamedAfterIdentityCheck(t *testing.T) {
	for _, mode := range []string{"apply", "apply occupied", "apply destination", "undo", "undo occupied", "undo destination"} {
		t.Run(mode, func(t *testing.T) {
			undo, occupied := strings.HasPrefix(mode, "undo"), strings.HasSuffix(mode, "occupied")
			destinationChanged := strings.HasSuffix(mode, "destination")
			s := newSite(t)
			s.Members[accA] = []string{"lumen"}
			s.Projects["lumen"] = []map[string]any{{"id": "site", "repos": []string{"github.com/org/site"}}}
			h := newHarness(t, s, accA)
			home, err := CanonicalFolder(h.e.opt.OnboardHome)
			if err != nil {
				t.Fatal(err)
			}
			folder := onboardRepo(t, filepath.Join(home, "site"), "git@github.com:org/site")
			armed := !undo
			var attempted OnboardMove
			var occupant, moved [2]uint64
			h.e.opt.OnboardFS = onboardVolumeFixture{rename: func(from, to string) error {
				if !armed {
					return onboardRename(from, to)
				}
				attempted = OnboardMove{From: from, To: to}
				// The injected rename runs after the last source identity check.
				if err := os.Rename(from, from+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(from, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(from, "replacement"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				var err error
				moved, err = onboardIdentity(from)
				if err != nil {
					t.Fatal(err)
				}
				if err := onboardRename(from, to); err != nil {
					t.Fatal(err)
				}
				if occupied {
					if err := os.Mkdir(from, 0700); err != nil {
						t.Fatal(err)
					}
					occupant, err = onboardIdentity(from)
					if err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}, afterSnapshot: func(_, to string) {
				if !armed || !destinationChanged {
					return
				}
				if err := os.Rename(to, to+".moved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(to, 0700); err != nil {
					t.Fatal(err)
				}
				var err error
				occupant, err = onboardIdentity(to)
				if err != nil {
					t.Fatal(err)
				}
			}}
			h.login()
			ctx := context.Background()
			p, err := h.e.OnboardPlan(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			selected := OnboardSelection{PlanID: p.ID, Accept: []string{"site"}, Layout: map[string]string{"lumen": "organize"}}
			out, err := h.e.OnboardApply(ctx, selected)
			if err != nil {
				t.Fatal(err)
			}
			var failure string
			if undo {
				if len(out.Moved) != 1 {
					t.Fatalf("apply: %+v", out)
				}
				armed = true
				restored, err := h.e.OnboardUndo(p.ID)
				if err == nil || len(restored) != 0 {
					t.Fatalf("undo: %+v %v", restored, err)
				}
				failure = err.Error()
			} else {
				if len(out.Moved) != 0 || len(out.Applied) != 0 || len(out.Failed) != 1 {
					t.Fatalf("apply: %+v", out)
				}
				failure = out.Failed[0].Error
			}
			if failure != "changed_during_move: "+attempted.From+" → "+attempted.To {
				t.Fatalf("failure: %s", failure)
			}
			if _, err := os.Stat(filepath.Join(attempted.From+".original", ".git")); err != nil {
				t.Fatalf("planned folder was touched: %v", err)
			}
			if destinationChanged {
				if id, err := onboardIdentity(attempted.To); err != nil || id != occupant {
					t.Fatalf("unrelated destination moved: %v", err)
				}
				if _, err := os.Lstat(attempted.From); !os.IsNotExist(err) {
					t.Fatalf("unrelated destination was restored to source: %v", err)
				}
				if _, err := os.Stat(filepath.Join(attempted.To+".moved", "replacement")); err != nil {
					t.Fatalf("moved entry was touched again: %v", err)
				}
			} else if occupied {
				if id, err := onboardIdentity(attempted.From); err != nil || id != occupant {
					t.Fatalf("occupant was overwritten: %v", err)
				}
				if _, err := os.Stat(filepath.Join(attempted.To, "replacement")); err != nil {
					t.Fatalf("replacement was lost: %v", err)
				}
			} else {
				if _, err := os.Stat(filepath.Join(attempted.From, "replacement")); err != nil {
					t.Fatalf("replacement was left moved: %v", err)
				}
				if _, err := os.Lstat(attempted.To); !os.IsNotExist(err) {
					t.Fatalf("destination still occupied: %v", err)
				}
			}
			if got := h.e.Companies()[0].Projects["site"]; (!undo && got != "") || (undo && (got != attempted.From || got == folder)) {
				t.Fatalf("unexpected mapping: %q", got)
			}
			j, err := h.e.readOnboardJournal(p.ID)
			if err != nil || len(j.Moves) != 1 || j.Moves[0].Undone {
				t.Fatalf("journal: %+v %v", j, err)
			}

			m := j.Moves[0]
			if occupied || destinationChanged {
				if m.Misplaced == nil || m.Misplaced.OnboardMove != attempted {
					t.Fatalf("misplaced pair: %+v", m.Misplaced)
				}
				observedAt := attempted.From
				if destinationChanged {
					observedAt = attempted.To
				}
				detail := m.Misplaced
				if detail.Expected != m.Identity || detail.Moved == nil || *detail.Moved != moved || detail.Observed == nil || *detail.Observed != occupant || detail.ObservedAt != observedAt {
					t.Fatalf("misplaced identities: %+v", detail)
				}
			} else if m.Reverted == nil || *m.Reverted != attempted {
				t.Fatalf("reverted pair: %+v", m.Reverted)
			}
		})
	}
}
