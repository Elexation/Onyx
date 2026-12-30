package database

import (
	"context"
	"database/sql"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Elexation/onyx/internal/domain"
)

type SearchRepo struct {
	db *sql.DB
}

func NewSearchRepo(db *sql.DB) *SearchRepo {
	return &SearchRepo{db: db}
}

type FileEntry struct {
	Name    string
	Path    string
	IsDir   bool
	Size    int64
	ModTime int64
}

func (r *SearchRepo) Upsert(name, path string, isDir bool, size, modTime int64) error {
	_, err := r.db.Exec(`
		INSERT INTO files (name, path, is_dir, size, mod_time, indexed_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			name=excluded.name, is_dir=excluded.is_dir, size=excluded.size,
			mod_time=excluded.mod_time, indexed_at=excluded.indexed_at`,
		name, path, isDir, size, modTime, time.Now().Unix(),
	)
	return err
}

func (r *SearchRepo) UpsertBatch(items []FileEntry) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO files (name, path, is_dir, size, mod_time, indexed_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			name=excluded.name, is_dir=excluded.is_dir, size=excluded.size,
			mod_time=excluded.mod_time, indexed_at=excluded.indexed_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().Unix()
	for _, item := range items {
		if _, err := stmt.Exec(item.Name, item.Path, item.IsDir, item.Size, item.ModTime, now); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (r *SearchRepo) Delete(path string) error {
	_, err := r.db.Exec("DELETE FROM files WHERE path = ?", path)
	return err
}

func (r *SearchRepo) DeleteTree(path string) error {
	lo, hi := childRange(path)
	_, err := r.db.Exec("DELETE FROM files WHERE path = ? OR (path >= ? AND path < ?)", path, lo, hi)
	return err
}

// Search runs the MATCH under ctx so an abandoned request frees its pool connection.
func (r *SearchRepo) Search(ctx context.Context, query string, limit int) ([]domain.SearchResult, int, error) {
	ftsQuery := buildFTSQuery(query)
	if ftsQuery == "" {
		return nil, 0, nil
	}

	rows, err := r.db.QueryContext(ctx, `
		SELECT f.name, f.path, f.is_dir
		FROM file_search s
		JOIN files f ON f.id = s.rowid
		WHERE file_search MATCH ?
		ORDER BY rank
		LIMIT ?`, ftsQuery, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	results := make([]domain.SearchResult, 0)
	for rows.Next() {
		var sr domain.SearchResult
		if err := rows.Scan(&sr.Name, &sr.Path, &sr.IsDir); err != nil {
			return nil, 0, err
		}
		results = append(results, sr)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	var total int
	err = r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM file_search WHERE file_search MATCH ?", ftsQuery).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	return results, total, nil
}

func (r *SearchRepo) DeleteStale(olderThan int64) (int64, error) {
	res, err := r.db.Exec("DELETE FROM files WHERE indexed_at < ?", olderThan)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// KeepTree marks path and everything under it as seen, so DeleteStale spares what a scan could not read
func (r *SearchRepo) KeepTree(path string) error {
	lo, hi := childRange(path)
	_, err := r.db.Exec("UPDATE files SET indexed_at = ? WHERE path = ? OR (path >= ? AND path < ?)", time.Now().Unix(), path, lo, hi)
	return err
}

// UpdatePath bumps indexed_at so a concurrent scan's DeleteStale keeps the row.
func (r *SearchRepo) UpdatePath(oldPath, newPath, newName string) error {
	_, err := r.db.Exec("UPDATE files SET path = ?, name = ?, indexed_at = ? WHERE path = ?", newPath, newName, time.Now().Unix(), oldPath)
	return err
}

func (r *SearchRepo) UpdatePathPrefix(oldPrefix, newPrefix string) error {
	newName := newPrefix[strings.LastIndex(newPrefix, "/")+1:]
	lo, hi := childRange(oldPrefix)
	_, err := r.db.Exec(`
		UPDATE files SET
			path = ? || substr(path, ?),
			name = CASE WHEN path = ? THEN ? ELSE name END,
			indexed_at = ?
		WHERE path = ? OR (path >= ? AND path < ?)`,
		newPrefix, utf8.RuneCountInString(oldPrefix)+1, oldPrefix, newName, time.Now().Unix(), oldPrefix, lo, hi,
	)
	return err
}

// Each prefix phrase is ANDed into the MATCH; cap them to bound query cost.
const maxFTSTokens = 16

// buildFTSQuery builds an FTS5 prefix query from user input. Each token is
// emitted as a quoted prefix phrase ("report.pdf"*) so filename punctuation
// and bare AND/OR/NOT match literally instead of raising FTS5 syntax errors.
func buildFTSQuery(input string) string {
	// "-" must become a space, not be stripped: the unicode61 tokenizer
	// indexes "my-file" as "my","file", so the query must split the same way.
	cleaned := strings.NewReplacer("-", " ", "\x00", " ").Replace(input)

	tokens := strings.Fields(cleaned)
	out := make([]string, 0, min(len(tokens), maxFTSTokens))
	seen := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		// All-punctuation tokens tokenize to an empty phrase; skip them.
		if !strings.ContainsFunc(t, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
			continue
		}
		if seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, `"`+strings.ReplaceAll(t, `"`, `""`)+`"*`)
		if len(out) == maxFTSTokens {
			break
		}
	}
	return strings.Join(out, " ")
}

// childRange bounds every path under dir, byte-exact unlike LIKE ("0" is the byte after "/").
func childRange(dir string) (lo, hi string) {
	p := strings.TrimSuffix(dir, "/")
	return p + "/", p + "0"
}
