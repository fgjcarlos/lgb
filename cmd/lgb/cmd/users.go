// users.go — lgb users command group.
//
// User management runs directly against the data directory, so the gateway
// must be stopped first (documented in docs/deployment.md; no lock detection).
package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/datadir"
)

// NewUsersCmd returns the users command group.
func NewUsersCmd(d *Deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "users",
		Short: "User account management commands",
	}
	cmd.AddCommand(
		newUsersListCmd(d),
		newUsersCreateCmd(d),
		newUsersDeleteCmd(d),
		newUsersSetRoleCmd(d),
		newUsersResetPasswordCmd(d),
	)
	return cmd
}

func newUsersListCmd(d *Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List users (stop the gateway first)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUsersList(cmd.Context(), d, cmd.OutOrStdout())
		},
	}
}

func newUsersCreateCmd(d *Deps) *cobra.Command {
	var role string
	cmd := &cobra.Command{
		Use:   "create <username> --role <role>",
		Short: "Create a user (stop the gateway first)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUsersCreate(cmd.Context(), d, args[0], auth.Role(role),
				cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&role, "role", "", "admin, operator or viewer")
	_ = cmd.MarkFlagRequired("role")
	return cmd
}

func newUsersDeleteCmd(d *Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <username>",
		Short: "Delete a user (stop the gateway first)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUsersDelete(cmd.Context(), d, args[0], cmd.OutOrStdout())
		},
	}
}

func newUsersSetRoleCmd(d *Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "set-role <username> <role>",
		Short: "Change a user's role (stop the gateway first)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUsersSetRole(cmd.Context(), d, args[0], auth.Role(args[1]), cmd.OutOrStdout())
		},
	}
}

func newUsersResetPasswordCmd(d *Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "reset-password <username>",
		Short: "Reset a user's password (stop the gateway first)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUsersResetPasswordTo(cmd.Context(), d, args[0],
				cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

// auditActorCLI is the audit username for user changes made from the CLI.
const auditActorCLI = "cli"

var errInvalidRole = errors.New("role must be admin, operator, or viewer")

// openUsers opens the existing user database. what names the operation in errors.
func openUsers(ctx context.Context, d *Deps, what string) (*auth.UserStore, string, error) {
	cfg := d.Config
	if cfg == nil {
		return nil, "", fmt.Errorf("users: config not loaded")
	}

	dataDir, err := datadir.Resolve(cfg, d.DataDir)
	if err != nil {
		return nil, "", fmt.Errorf("users: resolve datadir: %w", err)
	}

	path := filepath.Join(dataDir, "users.db")
	if _, err := os.Stat(path); err != nil {
		// Opening a missing database would create an empty one; a misleading,
		// success-looking empty users.db is worse than a clean error naming the
		// wrong --data-dir.
		return nil, "", fmt.Errorf("users: %s: no user database at %s: %w", what, path, err)
	}

	store, err := auth.OpenUserStore(ctx, path)
	if err != nil {
		return nil, "", fmt.Errorf("users: open user store: %w", err)
	}
	return store, dataDir, nil
}

// changeUsers makes one audited change. The audit log is opened before it, so a
// change that cannot be audited is not made. change returns the event to record
// and the message that reports success.
func changeUsers(ctx context.Context, d *Deps, what string, stdout io.Writer,
	change func(*auth.UserStore) (auth.AuditEvent, string, error),
) error {
	store, dataDir, err := openUsers(ctx, d, what)
	if err != nil {
		return err
	}
	defer store.Close()

	audit, err := auth.OpenAuditLogger(dataDir)
	if err != nil {
		return fmt.Errorf("users: %s: %w", what, err)
	}
	defer audit.Close()

	event, done, err := change(store)
	// readNewPassword's errors are already complete.
	if err != nil && strings.HasPrefix(err.Error(), "users: ") {
		return err
	}
	if err != nil {
		return fmt.Errorf("users: %s: %w", what, err)
	}
	event.Username = auditActorCLI
	if err := audit.Log(event); err != nil {
		return fmt.Errorf("users: %s, but the audit event could not be written: %w", done, err)
	}

	fmt.Fprintln(stdout, done)
	return nil
}

func runUsersList(ctx context.Context, d *Deps, stdout io.Writer) error {
	store, _, err := openUsers(ctx, d, "list users")
	if err != nil {
		return err
	}
	defer store.Close()

	users, err := store.List(ctx)
	if err != nil {
		return fmt.Errorf("users: list users: %w", err)
	}
	if d.JSON {
		return json.NewEncoder(stdout).Encode(users)
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tUSERNAME\tROLE\tCREATED")
	for _, u := range users {
		name := u.Username
		// A name with control characters must not reach the terminal as is.
		if q := strconv.Quote(name); q != `"`+name+`"` {
			name = q
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", u.ID, name, u.Role, u.CreatedAt.Format(time.RFC3339))
	}
	return w.Flush()
}

func runUsersCreate(ctx context.Context, d *Deps, username string, role auth.Role, stdin io.Reader, stdout, stderr io.Writer) error {
	what := fmt.Sprintf("create user %q", username)
	return changeUsers(ctx, d, what, stdout, func(store *auth.UserStore) (auth.AuditEvent, string, error) {
		var none auth.AuditEvent
		if username == "" {
			return none, "", errors.New("username is required")
		}
		if !role.Valid() {
			return none, "", errInvalidRole
		}
		// Fail before the password prompt when the name is taken.
		if _, err := store.GetByUsername(ctx, username); err == nil {
			return none, "", auth.ErrUserAlreadyExists
		} else if !errors.Is(err, auth.ErrUserNotFound) {
			return none, "", err
		}
		password, err := readNewPassword(stdin, stderr)
		if err != nil {
			return none, "", err
		}
		if err := auth.ValidatePassword(password); err != nil {
			return none, "", err
		}
		user, err := store.Create(ctx, username, password, role)
		if err != nil {
			return none, "", err
		}
		return auth.AuditEvent{Action: "user.create", TargetID: user.ID, Detail: user.AuditDetail()},
			fmt.Sprintf("user %q created with role %s", username, role), nil
	})
}

func runUsersDelete(ctx context.Context, d *Deps, username string, stdout io.Writer) error {
	what := fmt.Sprintf("delete user %q", username)
	return changeUsers(ctx, d, what, stdout, func(store *auth.UserStore) (auth.AuditEvent, string, error) {
		var none auth.AuditEvent
		user, err := store.GetByUsername(ctx, username)
		if err != nil {
			return none, "", err
		}
		if err := store.Delete(ctx, user.ID); err != nil {
			return none, "", err
		}
		return auth.AuditEvent{Action: "user.delete", TargetID: user.ID, Detail: user.AuditDetail()},
			fmt.Sprintf("user %q deleted", username), nil
	})
}

func runUsersSetRole(ctx context.Context, d *Deps, username string, role auth.Role, stdout io.Writer) error {
	what := fmt.Sprintf("set role of %q", username)
	return changeUsers(ctx, d, what, stdout, func(store *auth.UserStore) (auth.AuditEvent, string, error) {
		var none auth.AuditEvent
		if !role.Valid() {
			return none, "", errInvalidRole
		}
		user, err := store.GetByUsername(ctx, username)
		if err != nil {
			return none, "", err
		}
		if err := store.UpdateRole(ctx, user.ID, role); err != nil {
			return none, "", err
		}
		user.Role = role
		return auth.AuditEvent{Action: "user.role_change", TargetID: user.ID, Detail: user.AuditDetail()},
			fmt.Sprintf("role of %q changed to %s", username, role), nil
	})
}

// runUsersResetPasswordTo validates and applies a new password for one user and
// writes an audit event. The password is read from stdin (hidden prompt on a
// TTY, one line otherwise) and never from arguments or flags.
func runUsersResetPasswordTo(ctx context.Context, d *Deps, username string, stdin io.Reader, stdout, stderr io.Writer) error {
	what := fmt.Sprintf("reset password for %q", username)
	return changeUsers(ctx, d, what, stdout, func(store *auth.UserStore) (auth.AuditEvent, string, error) {
		var none auth.AuditEvent
		user, err := store.GetByUsername(ctx, username)
		if err != nil {
			return none, "", err
		}

		// Read the secret only after the target is known, so a wrong --data-dir,
		// missing database, or unknown user fails without prompting.
		password, err := readNewPassword(stdin, stderr)
		if err != nil {
			return none, "", err
		}
		if err := auth.ValidatePassword(password); err != nil {
			return none, "", err
		}

		if err := store.UpdatePassword(ctx, user.ID, password); err != nil {
			return none, "", err
		}
		return auth.AuditEvent{Action: "user.password_reset", TargetID: user.ID, Detail: "password reset via CLI (gateway stopped)"},
			fmt.Sprintf("password updated for %q", username), nil
	})
}

// readNewPassword prompts twice with hidden input on a TTY and aborts on
// mismatch; piped input (automation, tests) is a single line.
func readNewPassword(stdin io.Reader, stderr io.Writer) (string, error) {
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(stderr, "New password: ")
		first, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(stderr)
		if err != nil {
			return "", fmt.Errorf("users: read password: %w", err)
		}
		fmt.Fprint(stderr, "Repeat password: ")
		second, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(stderr)
		if err != nil {
			return "", fmt.Errorf("users: read password: %w", err)
		}
		if !bytes.Equal(first, second) {
			return "", fmt.Errorf("users: passwords do not match")
		}
		return string(first), nil
	}

	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("users: read password: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}
