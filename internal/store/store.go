// Package store persists users, configs and config version history in SQLite.
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
)

type User struct {
	ID           int64
	Username     string
	ActiveConfig *int64
	CreatedAt    time.Time
	ModifiedAt   time.Time
}

type Config struct {
	ID                  int64
	UserID              int64
	Name                string
	Content             string
	LastUsedWithVersion *string
	CreatedAt           time.Time
	ModifiedAt          time.Time
}

// Version is a snapshot of a config's content before it was overwritten.
type Version struct {
	ID                  int64
	ConfigID            int64
	Content             string
	LastUsedWithVersion *string
	CreatedAt           time.Time
}

// ConfigPatch holds the optional fields of a partial config update; nil means "leave unchanged".
type ConfigPatch struct {
	Name                *string
	Content             *string
	LastUsedWithVersion **string
}

type Store struct {
	db *sql.DB
	// HistoryLimit is the number of previous versions kept per config; 0 disables history.
	HistoryLimit int
	now          func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	username      TEXT    NOT NULL UNIQUE,
	token_hash    TEXT    NOT NULL UNIQUE,
	active_config INTEGER NULL,
	created_at    INTEGER NOT NULL,
	modified_at   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS configs (
	id                     INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id                INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name                   TEXT    NOT NULL,
	content                TEXT    NOT NULL,
	last_used_with_version TEXT    NULL,
	created_at             INTEGER NOT NULL,
	modified_at            INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS configs_user ON configs(user_id);
CREATE TABLE IF NOT EXISTS config_versions (
	id                     INTEGER PRIMARY KEY AUTOINCREMENT,
	config_id              INTEGER NOT NULL REFERENCES configs(id) ON DELETE CASCADE,
	content                TEXT    NOT NULL,
	last_used_with_version TEXT    NULL,
	created_at             INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS config_versions_config ON config_versions(config_id, id);
`

// Open opens (and migrates) the SQLite database at path.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A single connection serialises writes and avoids SQLITE_BUSY; the load is tiny.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Store{db: db, HistoryLimit: 50, now: time.Now}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func ms(t time.Time) int64      { return t.UnixMilli() }
func fromMS(v int64) time.Time  { return time.UnixMilli(v).UTC() }
func HashToken(t string) string { h := sha256.Sum256([]byte(t)); return hex.EncodeToString(h[:]) }

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// ---- users ----

// CreateUser creates a user and returns the plaintext token (shown only once).
func (s *Store) CreateUser(ctx context.Context, username string) (*User, string, error) {
	token, err := newToken()
	if err != nil {
		return nil, "", err
	}
	now := ms(s.now())
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users (username, token_hash, created_at, modified_at) VALUES (?, ?, ?, ?)`,
		username, HashToken(token), now, now)
	if isUnique(err) {
		return nil, "", ErrConflict
	}
	if err != nil {
		return nil, "", err
	}
	id, _ := res.LastInsertId()
	u, err := s.userBy(ctx, "id = ?", id)
	return u, token, err
}

// RotateToken replaces a user's token and returns the new plaintext token.
func (s *Store) RotateToken(ctx context.Context, username string) (string, error) {
	token, err := newToken()
	if err != nil {
		return "", err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE users SET token_hash = ?, modified_at = ? WHERE username = ?`,
		HashToken(token), ms(s.now()), username)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", ErrNotFound
	}
	return token, nil
}

func (s *Store) DeleteUser(ctx context.Context, username string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE username = ?`, username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UserByToken(ctx context.Context, token string) (*User, error) {
	return s.userBy(ctx, "token_hash = ?", HashToken(token))
}

func (s *Store) UserByName(ctx context.Context, username string) (*User, error) {
	return s.userBy(ctx, "username = ?", username)
}

func (s *Store) userBy(ctx context.Context, where string, arg any) (*User, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, username, active_config, created_at, modified_at FROM users WHERE `+where, arg)
	var u User
	var active sql.NullInt64
	var c, m int64
	if err := row.Scan(&u.ID, &u.Username, &active, &c, &m); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if active.Valid {
		u.ActiveConfig = &active.Int64
	}
	u.CreatedAt, u.ModifiedAt = fromMS(c), fromMS(m)
	return &u, nil
}

func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, username, active_config, created_at, modified_at FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var active sql.NullInt64
		var c, m int64
		if err := rows.Scan(&u.ID, &u.Username, &active, &c, &m); err != nil {
			return nil, err
		}
		if active.Valid {
			u.ActiveConfig = &active.Int64
		}
		u.CreatedAt, u.ModifiedAt = fromMS(c), fromMS(m)
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetActiveConfig sets (or clears, with nil) the user's active config. The config must belong to the user.
func (s *Store) SetActiveConfig(ctx context.Context, userID int64, configID *int64) error {
	if configID != nil {
		if _, err := s.GetConfig(ctx, userID, *configID); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE users SET active_config = ?, modified_at = ? WHERE id = ?`,
		configID, ms(s.now()), userID)
	return err
}

// ---- configs ----

const configCols = `id, user_id, name, content, last_used_with_version, created_at, modified_at`

func scanConfig(sc interface{ Scan(...any) error }) (*Config, error) {
	var c Config
	var luv sql.NullString
	var cr, mo int64
	if err := sc.Scan(&c.ID, &c.UserID, &c.Name, &c.Content, &luv, &cr, &mo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if luv.Valid {
		c.LastUsedWithVersion = &luv.String
	}
	c.CreatedAt, c.ModifiedAt = fromMS(cr), fromMS(mo)
	return &c, nil
}

// ListConfigs lists a user's configs; userID 0 lists configs of all users.
func (s *Store) ListConfigs(ctx context.Context, userID int64) ([]Config, error) {
	q := `SELECT ` + configCols + ` FROM configs`
	var args []any
	if userID != 0 {
		q += ` WHERE user_id = ?`
		args = append(args, userID)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Config{}
	for rows.Next() {
		c, err := scanConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// GetConfig returns a config owned by userID; userID 0 skips the ownership check.
func (s *Store) GetConfig(ctx context.Context, userID, id int64) (*Config, error) {
	q := `SELECT ` + configCols + ` FROM configs WHERE id = ?`
	args := []any{id}
	if userID != 0 {
		q += ` AND user_id = ?`
		args = append(args, userID)
	}
	return scanConfig(s.db.QueryRowContext(ctx, q, args...))
}

func (s *Store) CreateConfig(ctx context.Context, userID int64, name, content string, luv *string) (*Config, error) {
	now := s.now()
	if name == "" {
		name = fmt.Sprintf("Unnamed config (%s)", now.Format("2006-01-02"))
	}
	if content == "" {
		content = "{}"
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO configs (user_id, name, content, last_used_with_version, created_at, modified_at) VALUES (?, ?, ?, ?, ?, ?)`,
		userID, name, content, luv, ms(now), ms(now))
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.GetConfig(ctx, userID, id)
}

// UpdateConfig applies a partial update. When the content changes, the previous content is
// saved to the version history. modified_at only moves forward when something actually changed,
// so other devices are not told to re-download an identical config.
func (s *Store) UpdateConfig(ctx context.Context, userID, id int64, p ConfigPatch) (*Config, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	q := `SELECT ` + configCols + ` FROM configs WHERE id = ?`
	args := []any{id}
	if userID != 0 {
		q += ` AND user_id = ?`
		args = append(args, userID)
	}
	cur, err := scanConfig(tx.QueryRowContext(ctx, q, args...))
	if err != nil {
		return nil, err
	}

	next := *cur
	if p.Name != nil && *p.Name != "" {
		next.Name = *p.Name
	}
	if p.Content != nil {
		next.Content = *p.Content
	}
	if p.LastUsedWithVersion != nil {
		next.LastUsedWithVersion = *p.LastUsedWithVersion
	}

	contentChanged := next.Content != cur.Content
	changed := contentChanged || next.Name != cur.Name || !eqStrPtr(next.LastUsedWithVersion, cur.LastUsedWithVersion)
	if !changed {
		return cur, nil
	}

	// Keep modified_at strictly increasing so clients comparing timestamps always notice the change.
	mod := ms(s.now())
	if mod <= ms(cur.ModifiedAt) {
		mod = ms(cur.ModifiedAt) + 1
	}

	if contentChanged && s.HistoryLimit > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO config_versions (config_id, content, last_used_with_version, created_at) VALUES (?, ?, ?, ?)`,
			cur.ID, cur.Content, cur.LastUsedWithVersion, ms(cur.ModifiedAt)); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM config_versions WHERE config_id = ? AND id NOT IN (
				SELECT id FROM config_versions WHERE config_id = ? ORDER BY id DESC LIMIT ?)`,
			cur.ID, cur.ID, s.HistoryLimit); err != nil {
			return nil, err
		}
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE configs SET name = ?, content = ?, last_used_with_version = ?, modified_at = ? WHERE id = ?`,
		next.Name, next.Content, next.LastUsedWithVersion, mod, cur.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	next.ModifiedAt = fromMS(mod)
	return &next, nil
}

func (s *Store) DeleteConfig(ctx context.Context, userID, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM configs WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET active_config = NULL WHERE id = ? AND active_config = ?`, userID, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- history ----

func (s *Store) ListVersions(ctx context.Context, configID int64) ([]Version, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, config_id, content, last_used_with_version, created_at FROM config_versions WHERE config_id = ? ORDER BY id DESC`,
		configID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		var luv sql.NullString
		var c int64
		if err := rows.Scan(&v.ID, &v.ConfigID, &v.Content, &luv, &c); err != nil {
			return nil, err
		}
		if luv.Valid {
			v.LastUsedWithVersion = &luv.String
		}
		v.CreatedAt = fromMS(c)
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) GetVersion(ctx context.Context, configID, versionID int64) (*Version, error) {
	var v Version
	var luv sql.NullString
	var c int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, config_id, content, last_used_with_version, created_at FROM config_versions WHERE id = ? AND config_id = ?`,
		versionID, configID).Scan(&v.ID, &v.ConfigID, &v.Content, &luv, &c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if luv.Valid {
		v.LastUsedWithVersion = &luv.String
	}
	v.CreatedAt = fromMS(c)
	return &v, nil
}

// RestoreVersion makes a historical version the current content. The content being replaced is
// itself saved to history, so a restore can be undone. Clients with auto sync pick it up on their next poll.
func (s *Store) RestoreVersion(ctx context.Context, configID, versionID int64) (*Config, error) {
	v, err := s.GetVersion(ctx, configID, versionID)
	if err != nil {
		return nil, err
	}
	return s.UpdateConfig(ctx, 0, configID, ConfigPatch{Content: &v.Content})
}

func eqStrPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
