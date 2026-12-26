package doctor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/fgjcarlos/lgb/internal/aclstore"
	"github.com/fgjcarlos/lgb/internal/config"
	"github.com/fgjcarlos/lgb/internal/datadir"
)

// staleRulesCheck counts write ACL rules whose PLC or tag does not exist. The
// server runs it too, so it only reads: no store Open, which creates and migrates.
type staleRulesCheck struct {
	cfg *config.Config
}

func (c *staleRulesCheck) Name() string { return "acl-stale-rules" }

func (c *staleRulesCheck) Run(ctx context.Context) Result {
	count, err := c.count(ctx)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Result{Name: c.Name(), Status: StatusPass, Message: "no write rules or PLCs stored yet"}
	case err != nil:
		return Result{Name: c.Name(), Status: StatusWarn, Message: fmt.Sprintf("cannot check the write rules: %v", err)}
	case count > 0:
		return Result{Name: c.Name(), Status: StatusWarn, Message: fmt.Sprintf(
			"%d stale write rules (their PLC or tag does not exist); delete them on the Write ACL page", count)}
	}
	return Result{Name: c.Name(), Status: StatusPass, Message: "no stale write rules"}
}

func (c *staleRulesCheck) count(ctx context.Context) (int, error) {
	dir, err := datadir.Resolve(c.cfg, "")
	if err != nil {
		return 0, err
	}
	var rules []aclstore.ACLRule
	err = queryReadOnly(ctx, filepath.Join(dir, "acl.db"), `SELECT plc, tag FROM tag_acl`, func(plc, tag string) {
		rules = append(rules, aclstore.ACLRule{ID: int64(len(rules)), PLC: plc, Tag: tag})
	})
	if err != nil {
		return 0, err
	}
	var plcs []config.PLC
	err = queryReadOnly(ctx, filepath.Join(dir, "plcs.db"),
		`SELECT p.name, t.name FROM plc_tags t JOIN plcs p ON p.id = t.plc_id`, func(plc, tag string) {
			plcs = append(plcs, config.PLC{Name: plc, Tags: []config.TagDef{{Name: tag}}})
		})
	if err != nil {
		return 0, err
	}
	return len(aclstore.Stale(rules, plcs)), nil
}

// queryReadOnly runs a two-column query on an existing database without writing
// to it. A missing file is fs.ErrNotExist.
func queryReadOnly(ctx context.Context, path, query string, row func(a, b string)) (err error) {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = fmt.Errorf("%s: %w", path, err)
		}
	}()
	// A file: URI needs a leading slash (Windows drive letters) and escaping.
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	uri := url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro&_pragma=busy_timeout(1000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		row(a, b)
	}
	return rows.Err()
}
