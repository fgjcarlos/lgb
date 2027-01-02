package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/fgjcarlos/lgb/internal/auth"
	"github.com/fgjcarlos/lgb/internal/backup"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/datadir"
	"github.com/fgjcarlos/lgb/internal/historian"
	"github.com/fgjcarlos/lgb/internal/sqlutil"
)

// NewBackupCmd returns the backup subcommand with run and check subcommands.
func NewBackupCmd(d *Deps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Manage restic backups",
	}
	cmd.AddCommand(newBackupRunCmd(d))
	cmd.AddCommand(newBackupCheckCmd(d))
	return cmd
}

func newBackupRunCmd(d *Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run an immediate backup of the gateway state",
		Long: `Back up the historian, PLCs, write rules, users, audit trail and configuration
file to every configured repository.

The repository then holds password hashes and any secrets written in the
configuration file. Run it as the user of the gateway. It fails while a
scheduled or UI backup is running.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBackupTo(cmd.Context(), d, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

func newBackupCheckCmd(d *Deps) *cobra.Command {
	return &cobra.Command{
		Use:   "check",
		Short: "Verify integrity of all configured backup repositories",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBackupCheckTo(cmd.Context(), d, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
}

func runBackupTo(ctx context.Context, d *Deps, stdout, stderr io.Writer) error {
	if stderr == nil {
		stderr = os.Stderr
	}
	if stdout == nil {
		stdout = os.Stdout
	}

	cfg := d.Config
	if cfg == nil {
		return fmt.Errorf("backup: config not loaded")
	}
	if len(cfg.Backup.Repos) == 0 {
		fmt.Fprintln(stderr, "no backup repositories configured")
		return fmt.Errorf("backup: no repos configured")
	}

	resolvedPath, err := datadir.Resolve(cfg, d.DataDir)
	if err != nil {
		return fmt.Errorf("backup: resolve datadir: %w", err)
	}
	unlock, err := lockBackup(ctx, resolvedPath)
	if err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	defer unlock()
	fmt.Fprintln(stdout, "creating snapshot...")
	snapshotDir, err := snapshotState(ctx, resolvedPath, d.ConfigPath, nil)
	if err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	fmt.Fprintf(stdout, "snapshot created: %s\n", snapshotDir)

	repos := configRepos(cfg)
	mgr := backup.NewManager(nil, repos)

	fmt.Fprintf(stdout, "backing up to %d repositories...\n", len(repos))
	start := time.Now()
	if err := mgr.BackupAll(ctx, []string{snapshotDir}); err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	fmt.Fprintf(stdout, "backup complete in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}

// lockBackup keeps the gateway and `lgb backup run` from using backup-tmp at the
// same time. Hold it until restic has read the snapshot.
func lockBackup(ctx context.Context, dataDir string) (unlock func(), err error) {
	path := filepath.Join(dataDir, "backup.lock")
	unlock, err = sqlutil.Lock(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("lock %s, is another backup running?: %w", path, err)
	}
	return unlock, nil
}

// snapshotState rebuilds <dataDir>/backup-tmp with a consistent copy of the
// gateway state, under the live names so that a restore is a copy, and returns
// that directory. The UI, the schedule and `lgb backup run` all go through it.
// hist, when not nil, snapshots the historian through the server's own handle.
func snapshotState(ctx context.Context, dataDir, configPath string, hist *historian.Store) (string, error) {
	configFile, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("read configuration file: %w", err)
	}
	// From scratch: nothing of an earlier run reaches the repository.
	dir := filepath.Join(dataDir, "backup-tmp")
	// restic does not follow links: it would store only the link.
	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(dir); err != nil {
			return "", fmt.Errorf("snapshot: %w", err)
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	_ = os.Chmod(dir, 0o700) // earlier versions used 0755; a mount may refuse
	old, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	// Only the content: the directory may be a mount point.
	for _, entry := range old {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return "", fmt.Errorf("snapshot: %w", err)
		}
	}
	for _, name := range []string{"lgb.db", "plcs.db", "acl.db", "users.db"} {
		dst := filepath.Join(dir, name)
		if name == "lgb.db" && hist != nil {
			// A second connection would block the writer of a large historian.
			err = hist.VacuumInto(ctx, dst)
		} else {
			err = sqlutil.VacuumFile(ctx, filepath.Join(dataDir, name), dst)
		}
		// A database the gateway has not created is left out.
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("snapshot %s: %w", name, err)
		}
	}
	if err := auth.CopyAuditLog(dataDir, dir); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "lgb.yaml"), configFile, 0o600); err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	return dir, nil
}

func runBackupCheckTo(ctx context.Context, d *Deps, stdout, stderr io.Writer) error {
	if stderr == nil {
		stderr = os.Stderr
	}
	if stdout == nil {
		stdout = os.Stdout
	}

	cfg := d.Config
	if cfg == nil {
		return fmt.Errorf("backup: config not loaded")
	}
	if len(cfg.Backup.Repos) == 0 {
		fmt.Fprintln(stderr, "no backup repositories configured")
		return fmt.Errorf("backup: no repos configured")
	}

	repos := configRepos(cfg)
	mgr := backup.NewManager(nil, repos)

	fmt.Fprintf(stdout, "checking %d repositories...\n", len(repos))
	if err := mgr.CheckAll(ctx); err != nil {
		return fmt.Errorf("backup check: %w", err)
	}
	fmt.Fprintln(stdout, "all repositories OK")
	return nil
}

func configRepos(cfg *config.Config) []backup.Repository {
	repos := make([]backup.Repository, len(cfg.Backup.Repos))
	for i, r := range cfg.Backup.Repos {
		repos[i] = backup.Repository{URL: r.URL, Password: r.Password, Retention: backup.RetentionPolicy{
			KeepHourly:  r.Retention.KeepHourly,
			KeepDaily:   r.Retention.KeepDaily,
			KeepWeekly:  r.Retention.KeepWeekly,
			KeepMonthly: r.Retention.KeepMonthly,
			Prune:       r.Retention.Prune,
		}}
	}
	return repos
}
