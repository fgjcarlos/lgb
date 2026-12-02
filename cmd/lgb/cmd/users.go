// users.go — lgb users command group.
//
// Password recovery runs directly against the data directory, so the gateway
// must be stopped first (documented in docs/deployment.md; no lock detection).
package cmd

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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
	cmd.AddCommand(newUsersResetPasswordCmd(d))
	return cmd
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

// runUsersResetPasswordTo validates and applies a new password for one user and
// writes an audit event. The password is read from stdin (hidden prompt on a
// TTY, one line otherwise) and never from arguments or flags.
func runUsersResetPasswordTo(ctx context.Context, d *Deps, username string, stdin io.Reader, stdout, stderr io.Writer) error {
	cfg := d.Config
	if cfg == nil {
		return fmt.Errorf("users: config not loaded")
	}

	resolvedPath, err := datadir.Resolve(cfg, d.DataDir)
	if err != nil {
		return fmt.Errorf("users: resolve datadir: %w", err)
	}

	usersDBPath := filepath.Join(resolvedPath, "users.db")
	if _, err := os.Stat(usersDBPath); err != nil {
		// Opening a missing database would create an empty one; a misleading,
		// success-looking empty users.db is worse than a clean error naming the
		// wrong --data-dir.
		return fmt.Errorf("users: reset password for %q: no user database at %s: %w", username, usersDBPath, err)
	}

	store, err := auth.OpenUserStore(ctx, usersDBPath)
	if err != nil {
		return fmt.Errorf("users: open user store: %w", err)
	}
	defer store.Close()

	user, err := store.GetByUsername(ctx, username)
	if err != nil {
		return fmt.Errorf("users: reset password for %q: %w", username, err)
	}

	// Read the secret only after the target is known, so a wrong --data-dir,
	// missing database, or unknown user fails without prompting.
	password, err := readNewPassword(stdin, stderr)
	if err != nil {
		return err
	}
	if err := auth.ValidatePassword(password); err != nil {
		return fmt.Errorf("users: reset password for %q: %w", username, err)
	}

	if err := store.UpdatePassword(ctx, user.ID, password); err != nil {
		return fmt.Errorf("users: reset password for %q: %w", username, err)
	}

	audit, err := auth.OpenAuditLogger(resolvedPath)
	if err != nil {
		return fmt.Errorf("users: password updated for %q, but the audit event could not be written: %w", username, err)
	}
	defer audit.Close()
	if err := audit.Log(auth.AuditEvent{
		Action:   "user.password_reset",
		Username: auditActorCLI,
		TargetID: user.ID,
		Detail:   "password reset via CLI (gateway stopped)",
	}); err != nil {
		return fmt.Errorf("users: password updated for %q, but the audit event could not be written: %w", username, err)
	}

	fmt.Fprintf(stdout, "password updated for %q\n", username)
	return nil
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
