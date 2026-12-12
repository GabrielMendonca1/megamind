package megamind

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"
)

func DirectoryCommand(app core.App) *cobra.Command {
	root := &cobra.Command{Use: "megamind", Short: "Manage the local Megamind directory"}
	command := func(use string, n int, run func(core.App, []string) error) *cobra.Command {
		return &cobra.Command{Use: use, Args: cobra.ExactArgs(n), RunE: func(_ *cobra.Command, args []string) error {
			return app.RunInTransaction(func(tx core.App) error { return run(tx, args) })
		}}
	}
	root.AddCommand(command("link <account> <user>", 2, func(tx core.App, args []string) error { return directoryLink(tx, args[0], args[1]) }))
	root.AddCommand(command("remove-legacy <user>", 1, func(tx core.App, args []string) error {
		member, err := directoryFind(tx, "user", args[0])
		if err == nil && member != nil {
			return errors.New("linked members must be removed through the site")
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		result, err := tx.DB().NewQuery(`INSERT OR IGNORE INTO mm_directory_removed_legacy VALUES ({:user})`).Bind(dbx.Params{"user": args[0]}).Execute()
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		return directoryRemove(tx, args[0], "", 0)
	}))
	root.AddCommand(command("smoke-room <owner-email>", 1, func(tx core.App, args []string) error {
		return omniEnsurePrivateRoom(tx, SmokeRoom, args[0])
	}))
	root.AddCommand(command("oauth-smoke <owner-email>", 1, func(tx core.App, args []string) error {
		token, err := omniSmokeOAuthToken(tx, args[0])
		if err == nil {
			fmt.Println(token)
		}
		return err
	}))
	root.AddCommand(command("oauth-smoke-revoke", 0, func(tx core.App, _ []string) error { return omniSmokeOAuthRevoke(tx) }))
	root.AddCommand(command("enforce-directory", 0, func(tx core.App, _ []string) error {
		_, err := tx.DB().NewQuery(`UPDATE mm_directory_settings SET enforced=1 WHERE id=1`).Execute()
		return err
	}))
	return root
}
