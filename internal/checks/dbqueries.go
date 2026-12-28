package checks

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"sermo/internal/cfgval"
	"sermo/internal/conn"
	"sermo/internal/hostfs"
	"sermo/internal/netutil"
)

// CheckTypeDBQueries lists the statements a MySQL/MariaDB or PostgreSQL server
// is running. It is a watch-only type built by internal/app (like
// process_policy): the watch tracks duration or resource incidents per statement
// and publishes a bounded list for the Sessions panel.
const CheckTypeDBQueries = "db_queries"

// db_queries check keys.
const (
	CheckKeyDefaultsFile     = "defaults_file"
	CheckKeyUsers            = "users"
	CheckKeyMinDuration      = "min_duration"
	CheckKeyExcludeUsers     = "exclude_users"
	CheckKeyDatabases        = "databases"
	CheckKeyExcludeDatabases = "exclude_databases"
	CheckKeyStates           = "states"
	CheckKeyMaxQueryLength   = "max_query_length"
	CheckKeyMaxRows          = "max_rows"
	// CheckKeyAfter and CheckKeyMode configure a db_queries watch's opt-in
	// then.kill_query: how long a statement must run, and what to stop.
	CheckKeyAfter = "after"
	CheckKeyMode  = DataKeyMode
)

// db_queries result data keys, and the per-statement keys a fire's summary
// template reads.
const (
	DataKeyDBQueries        = "db_queries"
	DataKeyDBQueryIncidents = "db_query_incidents"
	DataKeyComplete         = "complete"
	DataKeyLongCount        = "long_count"
	DataKeyMatchedCount     = "matched_count"
	DataKeyUnknownCount     = "unknown_count"
	DataKeyOldestSeconds    = "oldest_seconds"
	DataKeyID               = CheckKeyID
	DataKeyUser             = CheckKeyUser
	DataKeyElapsed          = "elapsed"
)

// Kill modes: cancel the running statement, or close its whole connection.
const (
	DBQueryKillModeQuery      = "query"
	DBQueryKillModeConnection = "connection"
	// DBQueryKillModeSummary is the user-facing list of kill modes.
	DBQueryKillModeSummary = DBQueryKillModeQuery + " or " + DBQueryKillModeConnection
)

// ValidDBQueryKillMode reports whether mode is a kill mode.
func ValidDBQueryKillMode(mode string) bool {
	return mode == DBQueryKillModeQuery || mode == DBQueryKillModeConnection
}

const (
	dbQueryDefaultMaxLength = 1000
	dbQueryDefaultMaxRows   = 50
	// dbQueryFetchLimit bounds one sample regardless of max_rows. SQL fetches
	// one additional row to distinguish an exact limit from an incomplete list.
	dbQueryFetchLimit = 500
	// mysqlStartTolerance absorbs MySQL's whole-second TIME column when a
	// statement's start is derived from it.
	mysqlStartTolerance = 2 * time.Second
	msPerSecond         = 1000
	usPerMs             = 1000
	dbQueryDefaultUser  = "root"
	// dbQueryCommandKilled is the processlist command of a statement the
	// server is already stopping (rolling back before it disappears).
	dbQueryCommandKilled = "Killed"
	mariaDBVersionTag    = "MariaDB"
	// dbQueryIdentitySep joins the parts of a statement identity.
	dbQueryIdentitySep = ":"
	dbQueryNumberBase  = 10
)

// DBQuery is one running statement. The JSON names are the persisted snapshot
// and web API shape.
type DBQuery struct {
	Engine         string `json:"engine"`
	ID             int64  `json:"id"`
	QueryID        int64  `json:"query_id,omitempty"`
	User           string `json:"user"`
	Host           string `json:"host,omitempty"`
	Database       string `json:"database,omitempty"`
	Command        string `json:"command,omitempty"`
	State          string `json:"state,omitempty"`
	StartedUnixMS  int64  `json:"started_unix_ms,omitempty"`
	BackendStartUS int64  `json:"backend_start_us,omitempty"`
	QueryStartUS   int64  `json:"query_start_us,omitempty"`
	ElapsedSeconds int64  `json:"elapsed_seconds"`
	Query          string `json:"query"`
	Truncated      bool   `json:"truncated,omitempty"`
	Fingerprint    string `json:"fingerprint,omitempty"`
	Identity       string `json:"identity"`
	// DisplayIdentity stays stable while the watcher recognises the same
	// statement, including MySQL's estimated-start jitter. Presentation only:
	// cancellation always uses the latest Identity and fresh re-verification.
	DisplayIdentity string `json:"display_identity,omitempty"`
	// Long marks a match in a duration-only watch. A resource watch's optional
	// minimum age is an evaluation gate, not a duration incident.
	Long bool `json:"long,omitempty"`
	// Matched marks a statement currently satisfying this watch's thresholds.
	// Alerted retains an open incident while a required sample is unavailable.
	Matched bool `json:"matched,omitempty"`
	// Alerted marks a statement its watch already announced as an incident,
	// so a restarted daemon neither repeats the alert nor loses its recovery;
	// Announced, that the alert reached a live notifier, which then hears the
	// recovery too; AlertOwed, that a reload or a stop cut the alert's hook or
	// notification, which the next live cycle runs again.
	Alerted   bool `json:"alerted,omitempty"`
	Announced bool `json:"announced,omitempty"`
	AlertOwed bool `json:"alert_owed,omitempty"`
	// OSThreadID is the host thread (MySQL/MariaDB) or process (PostgreSQL)
	// running the statement, 0 when the server does not say.
	OSThreadID int64 `json:"os_tid,omitempty"`
	DBQueryUsage
}

// DBQueryUsage is a statement's sampled resource use, separate from the
// database's statement identity and alert state. Ready flags distinguish a
// measured zero from an unavailable sample.
type DBQueryUsage struct {
	// MemoryBytes is the connection's memory: MariaDB's MEMORY_USED, or the
	// PostgreSQL backend's resident memory. MemoryReady tells a measured zero
	// from an unknown.
	MemoryBytes int64 `json:"memory,omitempty"`
	MemoryReady bool  `json:"memory_ready,omitempty"`
	// CPU is the statement's thread or backend CPU share of the host since the
	// previous sample (the watch derives it from /proc for a local server).
	CPU float64 `json:"cpu,omitempty"`
	// CPUThread uses the same thread sample against one logical CPU: 100%
	// means that thread occupied a whole CPU. CPUReady applies to both rates.
	CPUThread float64 `json:"cpu_thread,omitempty"`
	CPUReady  bool    `json:"cpu_ready,omitempty"`
	// IORead/IOWrite are the thread's or backend's storage bytes per second
	// since the previous sample.
	IORead  float64 `json:"io_read,omitempty"`
	IOWrite float64 `json:"io_write,omitempty"`
	IOReady bool    `json:"io_ready,omitempty"`
}

// Elapsed is how long the statement has been running.
func (q DBQuery) Elapsed() time.Duration { return time.Duration(q.ElapsedSeconds) * time.Second }

// Stopping reports a statement the server is already stopping: cancelled from
// Sermo, another client or the server itself, and rolling back.
func (q DBQuery) Stopping() bool { return q.Command == dbQueryCommandKilled }

// Killable reports whether the statement can be targeted by a kill: it carries
// an identity and is not already being stopped.
func (q DBQuery) Killable() bool { return q.Identity != "" && !q.Stopping() }

// ItemKey is the statement's stable tracking key across samples. MySQL derives
// the start from a whole-second counter, so its key leaves the start out and
// SameStatement compares it with a tolerance; elsewhere the identity is exact.
func (q DBQuery) ItemKey() string {
	if q.Engine == SQLEngineMySQL {
		return dbQueryIdentity(q.ID, q.Fingerprint)
	}
	return q.Identity
}

// dbQueryIdentity joins a statement identity's parts. Every engine starts with
// the connection id; MySQL appends its fingerprint and derived start, MariaDB
// its QUERY_ID, PostgreSQL its backend and statement start.
func dbQueryIdentity(id int64, rest ...string) string {
	return strings.Join(append([]string{formatInt(id)}, rest...), dbQueryIdentitySep)
}

func formatInt(n int64) string { return strconv.FormatInt(n, dbQueryNumberBase) }

// SameStatement reports whether two samples describe the same running
// statement (and not a later statement on the same connection).
func (q DBQuery) SameStatement(other DBQuery) bool {
	if q.Engine != other.Engine || q.ID != other.ID {
		return false
	}
	if q.Engine != SQLEngineMySQL {
		return q.Identity == other.Identity
	}
	if q.Fingerprint != other.Fingerprint {
		return false
	}
	diff := time.Duration(q.StartedUnixMS-other.StartedUnixMS) * time.Millisecond
	return diff.Abs() <= mysqlStartTolerance
}

// DBQuerySelector narrows which statements count: the alert's users/databases
// filters, and the automatic kill's mandatory selector.
type DBQuerySelector struct {
	Users            []string
	ExcludeUsers     []string
	Databases        []string
	ExcludeDatabases []string
}

// Matches reports whether q passes the selector. Empty include lists match
// everything.
func (s DBQuerySelector) Matches(q DBQuery) bool {
	if len(s.Users) > 0 && !slices.Contains(s.Users, q.User) {
		return false
	}
	if slices.Contains(s.ExcludeUsers, q.User) {
		return false
	}
	if len(s.Databases) > 0 && !slices.Contains(s.Databases, q.Database) {
		return false
	}
	return !slices.Contains(s.ExcludeDatabases, q.Database)
}

// DBQueryConfig is a parsed db_queries check.
type DBQueryConfig struct {
	Engine       string // SQLEngineMySQL or conn.PostgresDriverName
	Conn         conn.Config
	DefaultsFile string
	MinDuration  time.Duration
	Selector     DBQuerySelector
	States       []string
	MaxLength    int
	MaxRows      int
	Timeout      time.Duration
	resources    []levelPred
	// server remembers what the MySQL/MariaDB server supports, shared by the
	// copies of this config; nil re-detects on every sample.
	server   *mysqlServerInfo
	postgres *postgresServerInfo
}

// mysqlServerInfo is what a MySQL/MariaDB server was found to support: its
// flavour (the processlist columns differ) and whether the thread-id columns
// answer. Neither changes while the server runs, so it is detected once and
// again only after a failed sample (a restart may have upgraded it).
type mysqlServerInfo struct {
	mu           sync.Mutex
	known        bool
	mariadb      bool
	threadSource bool
}

// Local reports whether the server runs on this host (a Unix socket or a
// loopback address), so its thread and process ids name local /proc entries.
func (cfg DBQueryConfig) Local() bool {
	target, err := cfg.target()
	if err != nil {
		return false
	}
	host := target.Host
	if target.Socket != "" || host == "" || host == netutil.Localhost {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Resolved returns cfg with its connection target resolved once — the
// defaults_file read — so one daemon cycle reads the option file once for
// both Local and the sample.
func (cfg DBQueryConfig) Resolved() (DBQueryConfig, error) {
	target, err := cfg.target()
	if err != nil {
		return cfg, err
	}
	cfg.Conn, cfg.DefaultsFile = target, ""
	return cfg, nil
}

// target is the connection the check dials. A mysql check's own fields come
// first, then its defaults_file, then the protocol defaults — resolved after
// the option file, so the file's socket, host and port are honoured.
func (cfg DBQueryConfig) target() (conn.Config, error) {
	if cfg.Engine != SQLEngineMySQL {
		return cfg.Conn, nil
	}
	return mysqlTarget(cfg.Conn, cfg.DefaultsFile)
}

// mysqlTarget resolves the connection a mysql/mariadb check dials (db_queries,
// sql with a defaults_file): its own fields first, then the option file, then
// the protocol defaults — resolved after the option file, so the file's socket,
// host and port are honoured.
func mysqlTarget(own conn.Config, defaultsFile string) (conn.Config, error) {
	c, err := mysqlConnWithDefaults(own, defaultsFile)
	if err != nil {
		return c, err
	}
	if _, resolved, ok := conn.Prepare(conn.ProtocolNameMySQL, c); ok {
		return resolved, nil
	}
	return c, nil
}

// ParseDBQueryConfig parses a db_queries check entry. Validation reports the
// same problems with config paths; this is the builder's guard.
func ParseDBQueryConfig(entry map[string]any) (DBQueryConfig, error) {
	engine := cfgval.AsString(entry[CheckKeyEngine])
	driver, ok := sqlEngineDriver(engine)
	if !ok || driver == SQLEngineSQLite {
		return DBQueryConfig{}, fmt.Errorf("db_queries check requires an engine (%s, %s or %s)",
			SQLEngineMySQL, SQLEngineMariaDB, SQLEnginePostgres)
	}
	minDuration := cfgval.Duration(entry[CheckKeyMinDuration])
	if _, present := entry[CheckKeyMinDuration]; present && minDuration <= 0 {
		return DBQueryConfig{}, errors.New("db_queries min_duration must be a positive duration")
	}
	resources, err := parseLevelPreds(entry, DBQueryResourceFields())
	if err != nil {
		return DBQueryConfig{}, err
	}
	if minDuration == 0 && len(resources) == 0 {
		return DBQueryConfig{}, errors.New("db_queries requires min_duration or a cpu, cpu_thread or memory threshold")
	}
	names, err := parseDBQueryNames(entry, CheckKeyUsers, CheckKeyExcludeUsers, CheckKeyDatabases, CheckKeyExcludeDatabases, CheckKeyStates)
	if err != nil {
		return DBQueryConfig{}, fmt.Errorf("db_queries %w", err)
	}
	cfg := DBQueryConfig{
		Engine:       driver,
		Conn:         ownConnConfig(engine, driver, entry),
		DefaultsFile: cfgval.AsString(entry[CheckKeyDefaultsFile]),
		MinDuration:  minDuration,
		resources:    resources,
		Selector: DBQuerySelector{
			Users:            names[CheckKeyUsers],
			ExcludeUsers:     names[CheckKeyExcludeUsers],
			Databases:        names[CheckKeyDatabases],
			ExcludeDatabases: names[CheckKeyExcludeDatabases],
		},
		States:    names[CheckKeyStates],
		MaxLength: dbQueryDefaultMaxLength,
		MaxRows:   dbQueryDefaultMaxRows,
		Timeout:   cfgval.Duration(entry[CheckKeyTimeout]),
		server:    &mysqlServerInfo{},
		postgres:  &postgresServerInfo{},
	}
	if driver == SQLEngineMySQL {
		if len(cfg.States) > 0 {
			return DBQueryConfig{}, errors.New("db_queries states applies to postgres only")
		}
	} else {
		if cfg.DefaultsFile != "" {
			return DBQueryConfig{}, errors.New("db_queries defaults_file applies to mysql/mariadb only")
		}
		if cfg.Conn.User == "" {
			return DBQueryConfig{}, errors.New("db_queries check (postgres) requires a user")
		}
		if len(cfg.States) == 0 {
			cfg.States = []string{pgStateActive}
		}
	}
	for key, dst := range map[string]*int{CheckKeyMaxQueryLength: &cfg.MaxLength, CheckKeyMaxRows: &cfg.MaxRows} {
		if raw, present := entry[key]; present {
			n, ok := cfgval.Int(raw)
			if !ok || n <= 0 {
				return DBQueryConfig{}, fmt.Errorf("db_queries %s must be a positive integer", key)
			}
			*dst = n
		}
	}
	return cfg, nil
}

// parseDBQueryNames reads the name lists under keys. A name that YAML read as a
// number is refused: without it the filter would match more statements than the
// operator declared, and an automatic kill could stop them.
func parseDBQueryNames(entry map[string]any, keys ...string) (map[string][]string, error) {
	lists := make(map[string][]string, len(keys))
	for _, key := range keys {
		names, err := cfgval.StrictStringList(entry[key])
		if err != nil {
			return nil, fmt.Errorf("%s must be a name or a list of names; quote a name YAML reads as a number", key)
		}
		lists[key] = names
	}
	return lists, nil
}

// ownConnConfig is a database check's own connection fields (db_queries, and
// sql with a defaults_file). A mysql check is left unresolved: its
// defaults_file fills what the check leaves unset before the protocol defaults
// do (see mysqlTarget).
func ownConnConfig(engine, driver string, entry map[string]any) conn.Config {
	if driver != SQLEngineMySQL {
		return sqlConnConfig(engine, entry)
	}
	c := databaseConnectionConfig(entry)
	c.Socket = cfgval.AsString(entry[CheckKeySocket])
	c.Port = connectionPort(entry)
	return c
}

// DBQueryKillSpec is a db_queries watch's opt-in then.kill_query.
type DBQueryKillSpec struct {
	After    time.Duration
	Mode     string
	Selector DBQuerySelector
}

// ParseDBQueryKill parses then.kill_query for a duration-only check.
// It is the one owner of the rules: the config validator reports
// its error under the field's path, the watch builder refuses to build.
func ParseDBQueryKill(raw any, cfg DBQueryConfig) (DBQueryKillSpec, error) {
	// A fresh target read can revalidate duration and selectors, but cannot
	// revalidate a CPU rate without another sampling interval. Resource checks
	// remain alert-only rather than acting on an old resource observation.
	if cfg.HasResourceThresholds() {
		return DBQueryKillSpec{}, errors.New("resource thresholds cannot be combined with then.kill_query; use a separate duration watch for automatic cancellation")
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return DBQueryKillSpec{}, errors.New("must be a mapping")
	}
	names, err := parseDBQueryNames(m, CheckKeyUsers, CheckKeyDatabases)
	if err != nil {
		return DBQueryKillSpec{}, err
	}
	spec := DBQueryKillSpec{
		After:    cfgval.Duration(m[CheckKeyAfter]),
		Mode:     cmp.Or(cfgval.String(m[CheckKeyMode]), DBQueryKillModeQuery),
		Selector: DBQuerySelector{Users: names[CheckKeyUsers], Databases: names[CheckKeyDatabases]},
	}
	switch {
	case spec.After <= 0:
		return DBQueryKillSpec{}, fmt.Errorf("%s is required as a positive duration", CheckKeyAfter)
	case spec.After < cfg.MinDuration:
		return DBQueryKillSpec{}, fmt.Errorf("%s must be at least %s (%s)", CheckKeyAfter, CheckKeyMinDuration, cfg.MinDuration)
	case !ValidDBQueryKillMode(spec.Mode):
		return DBQueryKillSpec{}, fmt.Errorf("%s must be %s", CheckKeyMode, DBQueryKillModeSummary)
	case len(spec.Selector.Users) == 0 && len(spec.Selector.Databases) == 0:
		return DBQueryKillSpec{}, fmt.Errorf("requires %s and/or %s: an automatic kill must name what it may stop", CheckKeyUsers, CheckKeyDatabases)
	}
	return spec, nil
}

// DBQuerySample is a bounded observation. An incomplete list cannot establish
// that an unlisted statement ended or that no other statement exceeds a limit.
type DBQuerySample struct {
	Queries  []DBQuery
	Complete bool
}

// SampleDBQueries lists the statements the server is running, longest first.
// The probe's own connection, idle connections and server threads
// (replication, event scheduler) are never listed.
func SampleDBQueries(ctx context.Context, cfg DBQueryConfig) (DBQuerySample, error) {
	db, err := cfg.open()
	if err != nil {
		return DBQuerySample{}, err
	}
	defer func() { _ = db.Close() }()
	return cfg.sampleList(ctx, db)
}

func (cfg DBQueryConfig) sampleList(ctx context.Context, db *sql.DB) (DBQuerySample, error) {
	queries, err := cfg.sample(ctx, db, 0)
	if err != nil {
		return DBQuerySample{}, err
	}
	sample := DBQuerySample{Queries: queries, Complete: true}
	if len(queries) > dbQueryFetchLimit {
		sample.Complete = false
		sample.Queries = slices.Clip(queries[:dbQueryFetchLimit])
	}
	return sample, nil
}

// sample reads statements on an open connection, per engine. A positive id
// restricts the read to the kill target before ordering and limiting the rows;
// zero lists all statements, longest first. Both paths use the same filters
// and decoding, so a targeted read never admits an idle or server thread.
func (cfg DBQueryConfig) sample(ctx context.Context, db *sql.DB, id int64) ([]DBQuery, error) {
	if cfg.Engine == SQLEngineMySQL {
		return sampleMySQLQueries(ctx, db, cfg.MaxLength, cfg.server, id)
	}
	return samplePostgresQueries(ctx, db, cfg.States, cfg.MaxLength, id, cfg.postgres)
}

func (cfg DBQueryConfig) open() (*sql.DB, error) {
	if cfg.Engine == SQLEngineMySQL {
		c, err := cfg.target()
		if err != nil {
			return nil, err
		}
		db, err := conn.OpenMySQLDB(c)
		if err != nil {
			return nil, fmt.Errorf("db_queries: connect: %w", err)
		}
		return db, nil
	}
	db, err := conn.OpenPostgresDB(cfg.Conn)
	if err != nil {
		return nil, fmt.Errorf("db_queries: connect: %w", err)
	}
	return db, nil
}

// mysqlExcludedCommands are server threads and idle connections, never a
// statement an operator could mean to cancel.
var mysqlExcludedCommands = []string{
	"Sleep", "Daemon", "Binlog Dump", "Binlog Dump GTID",
	"Slave_IO", "Slave_SQL", "Slave_worker", "Connect", "Register Slave",
}

var mysqlExcludedUsers = []string{"system user", "event_scheduler"}

// mysqlProcesslistQuery reads the processlist. MariaDB exposes millisecond
// TIME_MS and a per-statement QUERY_ID; MySQL only whole-second TIME.
//
// The OS thread comes from MariaDB's TID, or on MySQL from performance_schema
// (threadSource false drops them for a server that lacks the columns or
// refuses that table); only MariaDB reports a connection's memory.
func mysqlProcesslistQuery(mariadb, threadSource bool) string {
	elapsedMS, queryID, tid, memory, join := fmt.Sprintf("TIME * %d", msPerSecond), "0", "NULL", "NULL", ""
	switch {
	case mariadb && threadSource:
		elapsedMS, queryID, tid, memory = "TIME_MS", "QUERY_ID", "TID", "MEMORY_USED"
	case mariadb:
		elapsedMS, queryID = "TIME_MS", "QUERY_ID"
	case threadSource:
		tid, join = "t.THREAD_OS_ID", "LEFT JOIN performance_schema.threads t ON t.PROCESSLIST_ID = p.ID"
	}
	startedMS := fmt.Sprintf("CAST(ROUND(UNIX_TIMESTAMP(NOW(3)) * %d - %s) AS SIGNED)", msPerSecond, elapsedMS)
	crc := "CRC32(p.INFO)"
	if mariadb {
		// QUERY_ID supplies MariaDB's exact identity. Only rows without one
		// need the text fingerprint and estimated start used by MySQL.
		startedMS = "CASE WHEN QUERY_ID > 0 THEN 0 ELSE " + startedMS + " END"
		crc = "CASE WHEN QUERY_ID > 0 THEN NULL ELSE " + crc + " END"
	}
	return fmt.Sprintf(`SELECT p.ID, p.USER, IFNULL(p.HOST, ''), IFNULL(p.DB, ''), p.COMMAND, IFNULL(p.STATE, ''),
  CAST(ROUND(%[1]s) AS SIGNED), %[8]s, %[2]s,
  LEFT(p.INFO, ?), CHAR_LENGTH(p.INFO), %[10]s, %[6]s, %[7]s
FROM information_schema.PROCESSLIST p %[9]s
WHERE p.ID <> CONNECTION_ID() AND p.INFO IS NOT NULL
  AND p.COMMAND NOT IN (%[3]s) AND p.USER NOT IN (%[4]s)
  AND (? = 0 OR p.ID = ?)
ORDER BY 7 DESC LIMIT %[5]d`, elapsedMS, queryID, sqlStringList(mysqlExcludedCommands), sqlStringList(mysqlExcludedUsers),
		dbQueryFetchLimit+1, tid, memory, startedMS, join, crc)
}

func sqlStringList(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	return strings.Join(quoted, ", ")
}

func sampleMySQLQueries(ctx context.Context, db *sql.DB, maxLength int, server *mysqlServerInfo, id int64) ([]DBQuery, error) {
	if server == nil {
		server = &mysqlServerInfo{}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	out, err := server.sample(ctx, db, maxLength, id)
	if err != nil {
		server.known = false // detect afresh: the server may have changed
	}
	return out, err
}

// detect reads the server flavour once; a new detection retries the thread
// columns too.
func (s *mysqlServerInfo) detect(ctx context.Context, db *sql.DB) error {
	if s.known {
		return nil
	}
	var version string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		return fmt.Errorf("db_queries: version: %w", err)
	}
	s.known, s.mariadb, s.threadSource = true, strings.Contains(version, mariaDBVersionTag), true
	return nil
}

func (s *mysqlServerInfo) sample(ctx context.Context, db *sql.DB, maxLength int, id int64) ([]DBQuery, error) {
	if err := s.detect(ctx, db); err != nil {
		return nil, err
	}
	mariadb := s.mariadb
	rows, err := db.QueryContext(ctx, mysqlProcesslistQuery(mariadb, s.threadSource), maxLength+1, id, id)
	if s.threadSource && conn.MySQLStatementRefused(err) {
		// An older MariaDB without TID, or a MySQL that refuses
		// performance_schema: list the statements without threads, and keep
		// doing so rather than paying the failing query every cycle. Only the
		// server's own refusal is that lasting: one lost connection must not
		// cost the thread readings until some later sample fails.
		s.threadSource = false
		rows, err = db.QueryContext(ctx, mysqlProcesslistQuery(mariadb, false), maxLength+1, id, id)
	}
	if err != nil {
		return nil, fmt.Errorf("db_queries: processlist: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []DBQuery
	for rows.Next() {
		var r mysqlProcessRow
		if err := rows.Scan(&r.id, &r.user, &r.host, &r.db, &r.command, &r.state, &r.elapsedMS, &r.startedMS,
			&r.queryID, &r.info, &r.length, &r.crc, &r.tid, &r.memory); err != nil {
			return nil, fmt.Errorf("db_queries: scan: %w", err)
		}
		out = append(out, r.query(mariadb, maxLength))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db_queries: processlist: %w", err)
	}
	return out, nil
}

// mysqlProcessRow is one scanned processlist row, decoded by query.
type mysqlProcessRow struct {
	id, elapsedMS, startedMS          int64
	user, host, db, command, state    string
	queryID, length, crc, tid, memory sql.NullInt64
	info                              sql.NullString
}

func (r mysqlProcessRow) query(mariadb bool, maxLength int) DBQuery {
	q := DBQuery{
		Engine: SQLEngineMySQL, ID: r.id, User: r.user, Host: r.host, Database: r.db,
		Command: r.command, State: r.state,
		ElapsedSeconds: max(r.elapsedMS, 0) / msPerSecond,
		OSThreadID:     r.tid.Int64, MemoryBytes: r.memory.Int64, MemoryReady: r.memory.Valid,
	}
	q.Query, q.Truncated = dbQueryText(r.info.String, maxLength)
	if r.length.Int64 > int64(maxLength) {
		q.Truncated = true
	}
	if mariadb && r.queryID.Int64 > 0 {
		q.Engine, q.QueryID = SQLEngineMariaDB, r.queryID.Int64
		q.Identity = dbQueryIdentity(r.id, formatInt(r.queryID.Int64))
	} else {
		q.StartedUnixMS = r.startedMS
		q.Fingerprint = fmt.Sprintf("%08x%s%d", uint32(r.crc.Int64), dbQueryIdentitySep, r.length.Int64) //nolint:gosec // CRC32 fits uint32
		q.Identity = dbQueryIdentity(r.id, q.Fingerprint, formatInt(r.startedMS))
	}
	return q
}

// dbQueryText redacts credentials, collapses whitespace and truncates a
// statement to maxLength runes. Redaction runs first so a cut never splits a
// password literal into an unredacted fragment.
func dbQueryText(raw string, maxLength int) (string, bool) {
	text := strings.Join(strings.Fields(redactSQL(raw)), " ")
	if utf8.RuneCountInString(text) <= maxLength {
		return text, false
	}
	runes := []rune(text)
	return string(runes[:maxLength]), true
}

// sqlSecretLiteral is a quoted literal, terminated or cut off at the end of a
// truncated statement. PostgreSQL also takes E'…', U&'…', $$…$$ and $tag$…$tag$.
//
//nolint:gosec // G101: a pattern that finds credentials to redact, not one.
const sqlSecretLiteral = `(?:\$\$.*?(?:\$\$|$)|\$[A-Za-z_]\w*\$.*?(?:\$[A-Za-z_]\w*\$|$)|(?:E|U&)?'(?:[^'\\]|\\.|'')*(?:'|$)|"(?:[^"\\]|\\.|"")*(?:"|$))`

var sqlSecretPatterns = []*regexp.Regexp{
	// CREATE/ALTER USER … IDENTIFIED [WITH|VIA plugin] BY|AS|USING '…'
	regexp.MustCompile(`(?is)(\bIDENTIFIED\s+(?:(?:WITH|VIA)\s+\S+\s+)?(?:BY|AS|USING)\s+(?:PASSWORD\s+)?)` + sqlSecretLiteral),
	// MariaDB: IDENTIFIED VIA plugin … OR plugin USING|AS '…'
	regexp.MustCompile(`(?is)(\bOR\s+\S+\s+(?:USING|AS)\s+)` + sqlSecretLiteral),
	// PASSWORD('…'), OLD_PASSWORD('…')
	regexp.MustCompile(`(?is)(\b(?:OLD_)?PASSWORD\s*\(\s*)` + sqlSecretLiteral),
	// SET PASSWORD [FOR u] = '…'
	regexp.MustCompile(`(?is)(\bSET\s+PASSWORD\b[^=]*=\s*)` + sqlSecretLiteral),
	// CHANGE MASTER/REPLICATION SOURCE TO MASTER_PASSWORD='…', and
	// START REPLICA|SLAVE … PASSWORD='…'
	regexp.MustCompile(`(?is)(\b(?:MASTER_|SOURCE_)?PASSWORD\s*=\s*)` + sqlSecretLiteral),
	// ALTER USER … IDENTIFIED BY '…' REPLACE '<current password>'
	regexp.MustCompile(`(?is)(\bIDENTIFIED\b[^;]*?\bREPLACE\s+)` + sqlSecretLiteral),
	// PostgreSQL: [ENCRYPTED] PASSWORD '…'
	regexp.MustCompile(`(?is)(\bPASSWORD\s+)` + sqlSecretLiteral),
}

// sqlConninfoSecrets find the password of a connection string, which has no SQL
// syntax to match: it is the content of a literal (CREATE SUBSCRIPTION,
// dblink_connect, a FEDERATED table). Its keyword form quotes a value with
// spaces, and the literal around it doubles those quotes.
var sqlConninfoSecrets = []*regexp.Regexp{
	regexp.MustCompile(`(?is)(\b\w*password\s*=\s*)(?:''.*?(?:''|$)|[^\s'"]+)`),
	// Only a statement the server cut inside the password lacks the @: a
	// complete literal still holds its closing quote.
	regexp.MustCompile(`(://[^\s:/@'"]*:)[^\s/@'"]*(@|$)`),
}

var sqlStringLiteral = regexp.MustCompile(`(?s)` + sqlSecretLiteral)

const sqlRedacted = "'***'"

// redactSQL masks password literals in a statement: running statements are
// shown to read-only web users and sent to notifiers. Locate every secret
// in the original text: redacting a connection password first can change its
// quotes and expose a suffix of an enclosing SQL password literal.
func redactSQL(text string) string {
	const suffixStart = 4
	type span struct{ start, end int }
	var secrets []span
	collect := func(source string, patterns []*regexp.Regexp, offset int) {
		for _, pattern := range patterns {
			for _, match := range pattern.FindAllStringSubmatchIndex(source, -1) {
				// Patterns capture the prefix and, for a URL, the trailing @.
				end := match[1]
				if len(match) > suffixStart {
					end = match[suffixStart]
				}
				secrets = append(secrets, span{offset + match[3], offset + end})
			}
		}
	}
	collect(text, sqlSecretPatterns, 0)
	for _, bounds := range sqlStringLiteral.FindAllStringIndex(text, -1) {
		collect(text[bounds[0]:bounds[1]], sqlConninfoSecrets, bounds[0])
	}
	if len(secrets) == 0 {
		return text
	}
	slices.SortFunc(secrets, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	var redacted strings.Builder
	redacted.Grow(len(text))
	end := 0
	for i, secret := range secrets {
		if i > 0 && secret.start <= end {
			end = max(end, secret.end)
			continue
		}
		redacted.WriteString(text[end:secret.start])
		redacted.WriteString(sqlRedacted)
		end = secret.end
	}
	redacted.WriteString(text[end:])
	return redacted.String()
}

// mysqlConnWithDefaults fills the connection fields the check left unset from
// the [client] group of a MySQL option file — the procedure the mysql client
// itself uses as root (/root/.my.cnf). A missing file is not an error: the
// check then connects with its own fields. The user defaults to root, as the
// client's does for the root-run daemon.
func mysqlConnWithDefaults(cfg conn.Config, path string) (conn.Config, error) {
	if path != "" {
		opts, err := readMySQLOptionFile(path)
		if err != nil {
			return cfg, err
		}
		if cfg.User == "" {
			cfg.User = opts[mysqlOptionUser]
		}
		if cfg.Password == "" {
			cfg.Password = opts[mysqlOptionPassword]
		}
		if cfg.Socket == "" && cfg.Host == "" {
			cfg.Host = opts[mysqlOptionHost]
			// The file's socket names one local server. The check's own port may
			// name another one, and the client ignores the socket for a remote host.
			if cfg.Port == 0 && (cfg.Host == "" || cfg.Host == netutil.Localhost) {
				cfg.Socket = opts[mysqlOptionSocket]
			}
		}
		if cfg.Port == 0 {
			if port, err := strconv.Atoi(opts[mysqlOptionPort]); err == nil {
				cfg.Port = port
			}
		}
	}
	if cfg.User == "" {
		cfg.User = dbQueryDefaultUser
	}
	return cfg, nil
}

const (
	mysqlOptionUser     = "user"
	mysqlOptionPassword = "password"
	mysqlOptionSocket   = "socket"
	mysqlOptionHost     = "host"
	mysqlOptionPort     = "port"
)

// mysqlClientGroups are the option-file groups the mysql client reads, in
// increasing precedence.
var mysqlClientGroups = []string{"client", "client-server", "client-mariadb", "mysql"}

// readMySQLOptionFile reads the client connection options of a MySQL option
// file natively. Later groups in mysqlClientGroups override earlier ones;
// !include directives are not followed. A missing file yields no options.
func readMySQLOptionFile(path string) (map[string]string, error) {
	data, err := readFileIfExists(path)
	if err != nil || data == nil {
		return map[string]string{}, err
	}
	byGroup := map[string]map[string]string{}
	group := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' || line[0] == '!' {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			group = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if !slices.Contains(mysqlClientGroups, group) {
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		key = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(key)), "_", "-")
		switch key {
		case mysqlOptionUser, mysqlOptionPassword, mysqlOptionSocket, mysqlOptionHost, mysqlOptionPort:
		default:
			continue
		}
		if byGroup[group] == nil {
			byGroup[group] = map[string]string{}
		}
		byGroup[group][key] = mysqlOptionValue(value)
	}
	out := map[string]string{}
	for _, g := range mysqlClientGroups {
		maps.Copy(out, byGroup[g])
	}
	return out, nil
}

func readFileIfExists(path string) ([]byte, error) {
	data, err := hostfs.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// mysqlOptionEscapes are the sequences the client decodes in an option value;
// any other backslash stands for itself.
var mysqlOptionEscapes = strings.NewReplacer(`\b`, "\b", `\t`, "\t", `\n`, "\n", `\r`, "\r", `\s`, " ", `\"`, `"`, `\'`, "'", `\\`, `\`)

// mysqlOptionValue reads an option value as the mysql client does: without the
// trailing comment and the quotes around it, and with its escapes decoded.
func mysqlOptionValue(raw string) string {
	value := strings.TrimSpace(raw[:mysqlOptionEnd(raw)])
	if last := len(value) - 1; last > 0 && (value[0] == '"' || value[0] == '\'') && value[last] == value[0] {
		value = value[1:last]
	}
	return mysqlOptionEscapes.Replace(value)
}

// mysqlOptionEnd is where the comment of an option value starts: a # outside
// quotes, with or without a space before it.
func mysqlOptionEnd(raw string) int {
	var quote byte
	escaped := false
	for i := range len(raw) {
		char := raw[i]
		switch {
		case escaped:
			escaped = false
		case quote == 0 && char == '#':
			return i
		case quote == 0 && (char == '"' || char == '\''):
			quote = char
		case quote != 0 && char == '\\':
			escaped = true
		case char == quote:
			quote = 0
		}
	}
	return len(raw)
}

// DBQueriesFromData rehydrates the statement list a db_queries snapshot
// published, in memory ([]DBQuery) or decoded from the persisted JSON. The
// DBQuery JSON tags are the one schema.
//
// It returns a new slice: the decoded one may be the live slice a watch
// published, which readers share and must never modify.
func DBQueriesFromData(data map[string]any) []DBQuery {
	return dbQueriesFromValue(data[DataKeyDBQueries])
}

// DBQueryIncidentsFromData restores open incidents independently of the current
// list, so a restart neither repeats nor loses an alert.
func DBQueryIncidentsFromData(data map[string]any) []DBQuery {
	return dbQueriesFromValue(data[DataKeyDBQueryIncidents])
}

func dbQueriesFromValue(value any) []DBQuery {
	decoded := DecodeDataSlice[DBQuery](value)
	out := make([]DBQuery, 0, len(decoded))
	for i := range decoded {
		if decoded[i].Engine != "" && decoded[i].ID > 0 {
			out = append(out, decoded[i])
		}
	}
	return out
}

// DBQueryKill is a request to stop one listed statement. Identity is the
// statement's identity as listed; Require, set by the automatic path, is
// re-checked against the fresh sample before acting.
type DBQueryKill struct {
	ID       int64
	Identity string
	Mode     string
	Require  *DBQueryKillRequirement
}

// DBQueryKillRequirement is the automatic kill's condition: the statement must
// still match the selector and have run at least After.
type DBQueryKillRequirement struct {
	After    time.Duration
	Selector DBQuerySelector
	// Filter is the check's own users/databases filter: the watch never
	// stops a statement it was told to ignore.
	Filter DBQuerySelector
}

// ErrDBQueryChanged reports that the listed statement is no longer running (it
// finished, or its connection now runs another statement).
var ErrDBQueryChanged = errors.New("the statement is no longer running; refresh the list")

// KillDBQuery stops one statement after re-verifying, against a fresh target read,
// that the connection still runs exactly the listed statement. MariaDB cancels
// by QUERY_ID and PostgreSQL verifies and signals in one statement, so neither
// can hit a later statement; MySQL's KILL QUERY targets the connection, which
// leaves a documented sub-second race. It returns the statement it stopped.
func KillDBQuery(ctx context.Context, cfg DBQueryConfig, req DBQueryKill) (DBQuery, error) {
	if req.ID <= 0 || req.Identity == "" {
		return DBQuery{}, errors.New("a kill needs the statement id and identity")
	}
	if !ValidDBQueryKillMode(req.Mode) {
		return DBQuery{}, fmt.Errorf("kill mode must be %s", DBQueryKillModeSummary)
	}
	db, err := cfg.open()
	if err != nil {
		return DBQuery{}, err
	}
	defer func() { _ = db.Close() }()
	current, err := cfg.sample(ctx, db, req.ID)
	if err != nil {
		return DBQuery{}, err
	}
	target, err := verifyDBQueryTarget(current, req)
	if err != nil {
		return DBQuery{}, err
	}
	if cfg.Engine == SQLEngineMySQL {
		return target, killMySQLQuery(ctx, db, target, req.Mode)
	}
	return target, killPostgresQuery(ctx, db, target, req.Mode)
}

// verifyDBQueryTarget finds the requested statement in a fresh sample and
// checks it is still the listed one and, on the automatic path, still eligible.
func verifyDBQueryTarget(current []DBQuery, req DBQueryKill) (DBQuery, error) {
	for i := range current {
		q := current[i]
		if q.ID != req.ID {
			continue
		}
		if !identityMatches(q, req.Identity) {
			return DBQuery{}, ErrDBQueryChanged
		}
		if q.Stopping() {
			return DBQuery{}, fmt.Errorf("statement %d is already being stopped", q.ID)
		}
		if r := req.Require; r != nil {
			if q.Elapsed() < r.After || !r.Selector.Matches(q) || !r.Filter.Matches(q) {
				return DBQuery{}, fmt.Errorf("statement %d no longer meets the kill condition", q.ID)
			}
		}
		return q, nil
	}
	return DBQuery{}, ErrDBQueryChanged
}

// identityMatches decodes a listed identity for SameStatement, the owner of
// statement comparison and MySQL's whole-second start tolerance.
func identityMatches(q DBQuery, identity string) bool {
	listed := q
	listed.Identity = identity
	if q.Engine == SQLEngineMySQL {
		// A matching prefix already establishes the connection and fingerprint.
		rest, ok := strings.CutPrefix(identity, q.ItemKey()+dbQueryIdentitySep)
		if !ok {
			return false
		}
		started, err := strconv.ParseInt(rest, dbQueryNumberBase, 64)
		if err != nil {
			return false
		}
		listed.StartedUnixMS = started
	}
	return q.SameStatement(listed)
}

func killMySQLQuery(ctx context.Context, db *sql.DB, target DBQuery, mode string) error {
	var stmt string
	switch {
	case mode == DBQueryKillModeConnection:
		stmt = "KILL CONNECTION " + formatInt(target.ID)
	case target.QueryID > 0:
		stmt = "KILL QUERY ID " + formatInt(target.QueryID)
	default:
		stmt = "KILL QUERY " + formatInt(target.ID)
	}
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("%s: %w", stmt, err)
	}
	return nil
}
