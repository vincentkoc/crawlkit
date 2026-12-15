package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/openclaw/crawlkit/internal/sqlident"

	"modernc.org/sqlite"
)

const DefaultBusyTimeoutMillis = 5000

type Options struct {
	Path          string
	Schema        string
	SchemaVersion int
	MaxOpenConns  int
	MaxIdleConns  int
}

type Store struct {
	db   *sql.DB
	path string
}

type QueryResult struct {
	Columns []string         `json:"columns"`
	Rows    [][]any          `json:"rows"`
	Values  []map[string]any `json:"values,omitempty"`
}

// Open accepts literal filesystem paths, :memory:, or explicit SQLite URIs.
// On Windows, plain filesystem paths with trailing spaces or dots in a
// component are rejected before access because Win32 can alias neighboring files.
func Open(ctx context.Context, opts Options) (*Store, error) {
	path, err := resolveDBPath(opts.Path)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ensureDBFile(path); err != nil {
		return nil, err
	}
	path, err = pinRelativeDBPath(opts.Path, path)
	if err != nil {
		return nil, err
	}
	db, err := openDB(ctx, path, writeDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	configurePool(db, opts)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if err := tightenDBFilePerms(path); err != nil {
		_ = db.Close()
		return nil, err
	}
	store := &Store{db: db, path: opts.Path}
	if opts.SchemaVersion > 0 {
		current, err := store.SchemaVersion(ctx)
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		if current > opts.SchemaVersion {
			_ = db.Close()
			return nil, fmt.Errorf("database schema version %d is newer than supported version %d", current, opts.SchemaVersion)
		}
	}
	if opts.Schema != "" {
		if _, err := db.ExecContext(ctx, opts.Schema); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply schema: %w", err)
		}
	}
	if opts.SchemaVersion > 0 {
		if err := store.EnsureSchemaVersion(ctx, opts.SchemaVersion); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return store, nil
}

// OpenReadOnly accepts the same path forms as Open and opens read-only.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	resolved, err := resolveDBPath(path)
	if err != nil {
		return nil, err
	}
	if resolved != ":memory:" && !strings.HasPrefix(resolved, "file:") {
		if _, err := os.Stat(resolved); err != nil {
			return nil, fmt.Errorf("stat sqlite db: %w", err)
		}
	}
	resolved, err = pinRelativeDBPath(path, resolved)
	if err != nil {
		return nil, err
	}
	db, err := openDB(ctx, resolved, readOnlyDSN(resolved))
	if err != nil {
		return nil, fmt.Errorf("open sqlite readonly: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite readonly: %w", err)
	}
	return &Store{db: db, path: path}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

func (s *Store) WithTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

const createSchemaVersions = `create table if not exists main.schema_migrations(version integer not null)`

func (s *Store) EnsureSchemaVersion(ctx context.Context, version int) error {
	if version <= 0 {
		return nil
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, createSchemaVersions); err != nil {
			return fmt.Errorf("ensure schema_migrations: %w", err)
		}
		return advanceSchemaVersion(ctx, tx, version, nil)
	})
}

// Migrate applies a transaction-compatible change once when the stored version
// is below target. The callback receives the current version and must use tx
// for its database changes, leave transaction control and main.schema_migrations
// to Migrate, and stop on transaction-ending errors. The callback must finish
// using tx before it returns. Its changes and the new marker commit together.
// A newer stored version is an error.
//
// The empty version table may be initialized before the first migration. Open
// the database without Options.Schema or Options.SchemaVersion when managing its
// schema exclusively with Migrate.
func (s *Store) Migrate(ctx context.Context, target int, apply func(tx *sql.Tx, current int) error) error {
	if target <= 0 || apply == nil {
		return errors.New("schema migration requires a positive target and a callback")
	}
	exists, err := hasSchemaVersionTable(ctx, s.db)
	if err != nil {
		return err
	}
	if !exists {
		if _, err := s.db.ExecContext(ctx, createSchemaVersions); err != nil {
			return fmt.Errorf("initialize schema migrations: %w", err)
		}
	}
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		// Make the first statement a write so competing migrators read the
		// version after obtaining their turn, including on WAL databases.
		if _, err := tx.ExecContext(ctx, `delete from main.schema_migrations where 0`); err != nil {
			return fmt.Errorf("reserve schema migration: %w", err)
		}
		return advanceSchemaVersion(ctx, tx, target, apply)
	})
}

func advanceSchemaVersion(ctx context.Context, tx *sql.Tx, version int, apply func(*sql.Tx, int) error) error {
	exists, err := hasSchemaVersionTable(ctx, tx)
	if err != nil {
		return err
	}
	if !exists {
		return errors.New("main.schema_migrations must be a table")
	}
	var current int
	if err := tx.QueryRowContext(ctx, schemaVersionQuery).Scan(&current); err != nil {
		return err
	}
	if current > version {
		return fmt.Errorf("database schema version %d is newer than supported version %d", current, version)
	}
	if current == version {
		return nil
	}
	if apply != nil {
		// A constraint using ON CONFLICT ROLLBACK can end the SQLite
		// transaction while database/sql still has a live *sql.Tx.
		if _, err := tx.ExecContext(ctx, "savepoint crawlkit_migration"); err != nil {
			return fmt.Errorf("guard schema migration: %w", err)
		}
		if err := apply(tx, current); err != nil {
			return fmt.Errorf("apply schema migration to version %d: %w", version, err)
		}
		if _, err := tx.ExecContext(ctx, "release savepoint crawlkit_migration"); err != nil {
			return fmt.Errorf("schema migration lost its transaction: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `delete from main.schema_migrations`); err != nil {
		return fmt.Errorf("clear schema version: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `insert into main.schema_migrations(version) values(?)`, version); err != nil {
		return fmt.Errorf("write schema version: %w", err)
	}
	var rows, stored int
	if err := tx.QueryRowContext(ctx, `select count(*), coalesce(max(version), 0) from main.schema_migrations`).Scan(&rows, &stored); err != nil {
		return fmt.Errorf("verify schema version: %w", err)
	}
	if rows != 1 || stored != version {
		return fmt.Errorf("schema migration did not record version %d", version)
	}
	return nil
}

const schemaVersionQuery = `select coalesce(max(version), 0) from main.schema_migrations`

func hasSchemaVersionTable(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (bool, error) {
	rows, err := db.QueryContext(ctx, `select name from main.sqlite_schema where type = 'table'`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		// SQLite folds identifier letters independently of application collations.
		if sqlident.Key(name) == "schema_migrations" {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	exists, err := hasSchemaVersionTable(ctx, s.db)
	if err != nil || !exists {
		return 0, err
	}
	var version int
	err = s.db.QueryRowContext(ctx, schemaVersionQuery).Scan(&version)
	return version, err
}

func (s *Store) Query(ctx context.Context, query string, args ...any) (QueryResult, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return QueryResult{}, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return QueryResult{}, err
	}
	result := QueryResult{Columns: cols}
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return QueryResult{}, err
		}
		row := make([]any, len(cols))
		named := make(map[string]any, len(cols))
		for i, value := range values {
			row[i] = normalizeValue(value)
			named[cols[i]] = row[i]
		}
		result.Rows = append(result.Rows, row)
		result.Values = append(result.Values, named)
	}
	if err := rows.Err(); err != nil {
		return QueryResult{}, err
	}
	return result, nil
}

func QuoteIdent(name string) string {
	quoted, err := sqlident.Quote(name)
	if err != nil {
		panic(err.Error())
	}
	return quoted
}

func validatePath(path string) error {
	if path == "" {
		return errors.New("sqlite path is required")
	}
	if strings.IndexByte(path, 0) >= 0 {
		return errors.New("sqlite path contains a NUL byte")
	}
	if runtime.GOOS == "windows" && path != ":memory:" && !strings.HasPrefix(path, "file:") {
		if volume := filepath.VolumeName(path); len(volume) == 2 && volume[1] == ':' {
			path = path[2:]
		}
		for _, component := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
			if component != "." && component != ".." && strings.TrimRight(component, " .") != component {
				return fmt.Errorf("sqlite path has ambiguous trailing spaces or dots on Windows: %q", component)
			}
		}
	}
	return nil
}

// Bind ordinary paths to the working directory before the pool can open more
// connections. Preserve POSIX traversal through symlinks preceding "..".
func resolveDBPath(path string) (string, error) {
	if err := validatePath(path); err != nil {
		return "", err
	}
	if path == ":memory:" || strings.HasPrefix(path, "file:") {
		return path, nil
	}
	if _, leaf := filepath.Split(path); leaf == "" || leaf == "." || leaf == ".." {
		return "", errors.New("sqlite filesystem path must end in a filename")
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	if runtime.GOOS == "windows" {
		full, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		// Bind the existing prefix (including any working-directory junction)
		// before creating missing directories or the database.
		for dir := filepath.Dir(full); ; dir = filepath.Dir(dir) {
			physical, err := filepath.EvalSymlinks(dir)
			if err == nil {
				suffix, err := filepath.Rel(dir, full)
				if err != nil {
					return "", err
				}
				return filepath.Join(physical, suffix), nil
			}
			if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
				return "", err
			}
		}
	}
	// Bypass logical PWD so retargeting its symlink cannot redirect creation.
	dir, err := syscall.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve sqlite working directory: %w", err)
	}
	return strings.TrimSuffix(dir, "/") + "/" + path, nil
}

// Once the database exists, bind a relative name to the actual target before
// SQLite opens any connections. Getwd may contain a POSIX symlink or Windows
// junction that can be retargeted without changing the open database.
func pinRelativeDBPath(original, resolved string) (string, error) {
	if original == ":memory:" || strings.HasPrefix(original, "file:") || filepath.IsAbs(original) {
		return resolved, nil
	}
	target, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve sqlite file: %w", err)
	}
	return target, nil
}

// The first connection uses the original URI. Once SQLite has selected the
// main file, later connections can use its absolute name with the same options.
type fileConnector struct {
	driver.Connector
	pinned atomic.Pointer[driver.Connector]
}

func (c *fileConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if next := c.pinned.Load(); next != nil {
		return (*next).Connect(ctx)
	}
	return c.Connector.Connect(ctx)
}

// SQLite accepts literal percent signs in filenames, decodes valid escapes,
// and stops a field at %00. Keep the original query for the driver.
func sqliteURIField(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var field strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if b, err := url.PathUnescape(s[i : i+3]); err == nil {
				if b[0] == 0 {
					break
				}
				field.WriteByte(b[0])
				i += 2
				continue
			}
		}
		field.WriteByte(s[i])
	}
	return field.String()
}

// Return the relative filename only when the default filesystem resolves it.
func relativeURIName(path, query string) string {
	if tail, ok := strings.CutPrefix(path, "//"); ok {
		host, rest, found := strings.Cut(tail, "/")
		if !found || host != "" && host != "localhost" {
			return ""
		}
		path = "/" + rest
	}
	name := sqliteURIField(path)
	if name == "" || name == ":memory:" || filepath.IsAbs(name) {
		return ""
	}
	if runtime.GOOS == "windows" && name[0] == '/' && filepath.IsAbs(name[1:]) {
		return ""
	}
	var mode string
	for raw := range strings.SplitSeq(query, "&") {
		option, value, _ := strings.Cut(raw, "=")
		switch sqliteURIField(option) {
		case "vfs":
			if sqliteURIField(value) != "" {
				return ""
			}
		case "mode":
			mode = sqliteURIField(value)
		}
	}
	if mode == "memory" {
		return ""
	}
	return name
}

func openDB(ctx context.Context, path, dsn string) (*sql.DB, error) {
	if !strings.HasPrefix(path, "file:") {
		return sql.Open("sqlite", dsn)
	}
	rawName, query, _ := strings.Cut(strings.TrimPrefix(dsn, "file:"), "?")
	name := relativeURIName(rawName, query)
	if name == "" {
		return sql.Open("sqlite", dsn)
	}
	if runtime.GOOS != "windows" {
		cwd, err := syscall.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve sqlite working directory: %w", err)
		}
		return sql.Open("sqlite", fileDSN(strings.TrimSuffix(cwd, "/")+"/"+name, query))
	}
	// Windows treats a rooted name or a drive spelling as a Win32 path,
	// bypassing the SQLite data directory even when the name is drive-relative.
	if os.IsPathSeparator(name[0]) || filepath.VolumeName(name) != "" {
		if name[0] == '/' && len(name) >= 3 && name[2] == ':' && len(filepath.VolumeName(name[1:])) == 2 {
			name = name[1:]
		}
		full, err := filepath.Abs(name)
		if err != nil {
			return nil, err
		}
		return sql.Open("sqlite", fileDSN(full, query))
	}
	// Windows may resolve a relative filename under SQLite's configured
	// data directory. Bind the pool to the filename the VFS selected.
	base, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	connector := &fileConnector{Connector: base}
	db := sql.OpenDB(connector)
	name, err = mainDatabaseFile(ctx, db)
	if err == nil && name != "" {
		if !filepath.IsAbs(name) {
			err = fmt.Errorf("SQLite reported a relative main database filename %q", name)
		} else {
			var next driver.Connector
			next, err = sqlite.NewConnector(fileDSN(name, query))
			if err == nil {
				connector.pinned.Store(&next)
			}
		}
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func mainDatabaseFile(ctx context.Context, db *sql.DB) (string, error) {
	rows, err := db.QueryContext(ctx, "pragma database_list")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int
		var database, filename string
		if err := rows.Scan(&seq, &database, &filename); err != nil {
			return "", err
		}
		if database == "main" {
			return filename, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "", errors.New("SQLite did not report the main database")
}

func writeDSN(path string) string {
	return dsn(path, "_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)&_pragma=busy_timeout(5000)")
}

func readOnlyDSN(path string) string {
	return dsn(path, "mode=ro&_pragma=query_only(1)&_pragma=foreign_keys(1)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)&_pragma=busy_timeout(5000)")
}

func dsn(path, pragmas string) string {
	if path == ":memory:" {
		return "file:crawlkit-" + rand.Text() + "?mode=memory&cache=shared&" + pragmas
	}
	if strings.HasPrefix(path, "file:") {
		// SQLite ignores fragments; remove them before the driver parses pragmas.
		path, _, _ = strings.Cut(path, "#")
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		return path + sep + pragmas
	}
	return fileDSN(path, pragmas)
}

func fileDSN(path, pragmas string) string {
	if runtime.GOOS == "windows" {
		path = filepath.ToSlash(path)
		if filepath.VolumeName(path) != "" && !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	}
	u := url.URL{Scheme: "file", Path: path}
	return u.String() + "?" + pragmas
}

func ensureDBFile(path string) error {
	if path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil
	}
	dir, _ := filepath.Split(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create sqlite dir: %w", err)
	}
	return createDBTarget(path, publishDBFile)
}

// A final symlink can name a database that has yet to be created. Follow
// that link without opening an existing database descriptor: closing an
// unrelated descriptor for that inode can release POSIX SQLite locks.
func createDBTarget(path string, publish func(string, string) (consumed bool, err error)) error {
	for depth := 0; depth <= 40; depth++ {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("stat sqlite target: %w", err)
		}
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := prepareDBFile(path, publish); !errors.Is(err, os.ErrExist) {
				return err
			}
			// Another creator won the race. Recheck the winning entry.
		case err != nil:
			return err
		case info.Mode()&os.ModeSymlink == 0:
			return nil
		default:
			target, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("resolve sqlite target: %w", err)
			}
			if filepath.IsAbs(target) {
				path = target
			} else {
				dir, _ := filepath.Split(path)
				path = dir + target
			}
		}
	}
	return errors.New("too many pathname changes resolving sqlite file")
}

func prepareDBFile(path string, publish func(string, string) (consumed bool, err error)) (err error) {
	dir, _ := filepath.Split(path)
	file, err := os.CreateTemp(dir, ".crawlkit-db-*")
	if err != nil {
		return fmt.Errorf("prepare sqlite db: %w", err)
	}
	temp := file.Name()
	consumed := false
	if err = file.Close(); err == nil {
		consumed, err = publish(temp, path)
	}
	if !consumed {
		if cleanup := os.Remove(temp); cleanup != nil && !errors.Is(cleanup, os.ErrNotExist) {
			return fmt.Errorf("remove prepared sqlite file after publication result %v: %w", err, cleanup)
		}
	}
	return err
}

func tightenDBFilePerms(path string) error {
	if runtime.GOOS == "windows" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod sqlite db: %w", err)
	}
	return nil
}

func configurePool(db *sql.DB, opts Options) {
	maxOpen := opts.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = 1
	}
	maxIdle := opts.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = 1
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
}

func normalizeValue(value any) any {
	switch v := value.(type) {
	case []byte:
		return string(v)
	default:
		return v
	}
}
