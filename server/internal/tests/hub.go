//go:build testing

// Package tests opens companies for tests.
package tests

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/henrygd/beszel/internal/megamind"
	_ "github.com/henrygd/beszel/internal/migrations"
	"github.com/pocketbase/pocketbase/core"
)

// Company is one open company with its database.
type Company struct {
	core.App
	*megamind.Company
}

// Open opens a company in dir. The tests name it with MEGAMIND_TENANT (omni),
// MEGAMIND_NAME and APP_URL.
func Open(t testing.TB, dir string, github megamind.GitHub) *Company {
	t.Helper()
	settings := megamind.Settings{Slug: "omni", Name: "Omni", URL: "https://mainframe.example", Address: "https://mainframe.example", GitHub: github}
	if v := os.Getenv("MEGAMIND_TENANT"); v != "" {
		settings.Slug = v
	}
	if v := os.Getenv("MEGAMIND_NAME"); v != "" {
		settings.Name = v
	}
	if v := os.Getenv("APP_URL"); v != "" {
		settings.URL = v
	}
	c, err := megamind.Open(dir, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return &Company{App: megamind.AppForTest(c), Company: c}
}

// CreateUser adds an active member.
func CreateUser(app core.App, email, _ string) (*core.Record, error) {
	return CreateUserWithRole(app, email, "", "user")
}

func CreateUserWithRole(app core.App, email, _, role string) (*core.Record, error) {
	user, err := megamind.MemberForTest(app, email, "creator")
	if err != nil {
		return nil, err
	}
	user.Set("role", role)
	return user, app.Save(user)
}

// Handler serves the company. A bearer that is a user's PocketBase token
// stands for that person's browser session on the server.
func (c *Company) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if user, err := c.App.FindAuthRecordByToken(token, core.TokenTypeAuth); token != "" && err == nil {
			r = r.Clone(megamind.WithBrowser(r.Context(), megamind.Browser{Account: megamind.AccountForTest(c.App, user.Id), Valid: func() bool {
				_, err := c.App.FindAuthRecordByToken(token, core.TokenTypeAuth)
				return err == nil
			}}))
			r.Header.Del("Authorization")
		}
		c.Company.ServeHTTP(w, r)
	})
}
