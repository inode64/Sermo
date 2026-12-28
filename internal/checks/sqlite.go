package checks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"modernc.org/sqlite" // also registers the "sqlite" database/sql driver (pure Go)
	sqlite3 "modernc.org/sqlite/lib"

	"sermo/internal/hostfs"
)

const (
	sqliteBusyTimeoutMS        = 2000
	sqliteIntegrityOK          = "ok"
	sqliteIntegrityPragma      = "PRAGMA integrity_check;"
	sqliteQuickPragma          = "PRAGMA quick_check;"
	sqliteURIScheme            = "file"
	sqliteReadOnlyQueryPattern = "mode=ro&_pragma=busy_timeout(%d)"
	// An extended result code keeps its primary code in the low byte.
	sqlitePrimaryCodeMask = 0xff
)

// sqliteReadOnlyDSN builds the URI SQLite opens read-only. The path is escaped
// as a URI path: interpolated raw, a '?' or '#' in it would end the path there,
// so SQLite would open that prefix read-write (the driver's default flags,
// creating it if missing) and read the path's tail as parameters.
func sqliteReadOnlyDSN(path string) string {
	uri := url.URL{Scheme: sqliteURIScheme, Path: path, RawQuery: fmt.Sprintf(sqliteReadOnlyQueryPattern, sqliteBusyTimeoutMS)}
	return uri.String()
}

// sqliteCheck verifies a SQLite database file is healthy by running SQLite's
// integrity check. It passes (health-style, OK==true) when the check reports
// "ok"; a missing file or corruption fails it, and a file that cannot be read or
// is not a database leaves it unavailable. The file is opened read-only so the
// check never modifies it. With quick set it runs the faster PRAGMA quick_check
// (skips some per-row checks).
type sqliteCheck struct {
	base
	path  string
	quick bool
}

func (c sqliteCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	if _, err := hostfs.StatTarget(c.path); err != nil {
		if os.IsNotExist(err) {
			return c.result(false, fmt.Sprintf("%s: %v", c.path, err), start)
		}
		return c.unavailableResult(fmt.Sprintf("%s: %v", c.path, err), start)
	}

	db, err := sql.Open(SQLEngineSQLite, sqliteReadOnlyDSN(c.path))
	if err != nil {
		return c.unavailableResult(fmt.Sprintf("open %s: %v", c.path, err), start)
	}
	defer func() { _ = db.Close() }()

	pragma := sqliteIntegrityPragma
	if c.quick {
		pragma = sqliteQuickPragma
	}
	// A healthy database returns a single "ok" row; a corrupt one returns up to
	// 100 problem rows. Read them all so the failure message carries the real
	// detail instead of only the first line.
	rows, err := db.QueryContext(ctx, pragma)
	if err != nil {
		return c.readFailure(err, start)
	}
	defer func() { _ = rows.Close() }()
	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return c.readFailure(err, start)
		}
		if line != sqliteIntegrityOK {
			problems = append(problems, line)
		}
	}
	if err := rows.Err(); err != nil {
		return c.readFailure(err, start)
	}
	if len(problems) > 0 {
		return c.result(false, fmt.Sprintf("%s: %s", c.path, strings.Join(problems, "; ")), start)
	}

	res := c.result(true, c.path+": integrity ok", start)
	res.Data = map[string]any{DataKeyPath: c.path}
	return res
}

// readFailure tells a damaged database from one the check could not examine:
// SQLite stops at some damage with an error instead of listing it in the rows.
func (c sqliteCheck) readFailure(err error, start time.Time) Result {
	msg := fmt.Sprintf("%s: %v", c.path, err)
	if sqliteErr, ok := errors.AsType[*sqlite.Error](err); ok && sqliteErr.Code()&sqlitePrimaryCodeMask == sqlite3.SQLITE_CORRUPT {
		return c.result(false, msg, start)
	}
	return c.unavailableResult(msg, start)
}
