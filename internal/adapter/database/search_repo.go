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

// SyncBatch writes the items that are new or changed. Returns the row ids of the others, which it leaves alone.
func (r *SearchRepo) SyncBatch(items []FileEntry) (unchanged []int64, err error) {
	// Read outside the transaction: one that reads before it writes fails at once if another write gets in between
	changed, unchanged, err := r.compare(items)
	if err != nil || len(changed) == 0 {
		return unchanged, err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`
		INSERT INTO files (name, path, is_dir, size, mod_time, indexed_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			name=excluded.name, is_dir=excluded.is_dir, size=excluded.size,
			mod_time=excluded.mod_time, indexed_at=excluded.indexed_at`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	now := time.Now().Unix()
	for _, item := range changed {
		if _, err := stmt.Exec(item.Name, item.Path, item.IsDir, item.Size, item.ModTime, now); err != nil {
			return nil, err
		}
	}

	return unchanged, tx.Commit()
}

// compare splits items into those that differ from their stored row or have none, and the row ids of the rest
func (r *SearchRepo) compare(items []FileEntry) (changed []FileEntry, unchanged []int64, err error) {
	if len(items) == 0 {
		return nil, nil, nil
	}
	args := make([]any, len(items))
	for i, item := range items {
		args[i] = item.Path
	}
	rows, err := r.db.Query("SELECT id, name, path, is_dir, size, mod_time FROM files WHERE path IN (?"+strings.Repeat(",?", len(items)-1)+")", args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type row struct {
		id    int64
		entry FileEntry
	}
	stored := make(map[string]row, len(items))
	for rows.Next() {
		var s row
		if err := rows.Scan(&s.id, &s.entry.Name, &s.entry.Path, &s.entry.IsDir, &s.entry.Size, &s.entry.ModTime); err != nil {
			return nil, nil, err
		}
		stored[s.entry.Path] = s
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	for _, item := range items {
		if s, ok := stored[item.Path]; ok && s.entry == item {
			unchanged = append(unchanged, s.id)
		} else {
			changed = append(changed, item)
		}
	}
	return changed, unchanged, nil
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

// maxRanked bounds how many matches a broad search scores; the rest only count toward the total
const maxRanked = 50000

// Search runs the MATCH under ctx so an abandoned request frees its pool connection.
func (r *SearchRepo) Search(ctx context.Context, query string, limit int) ([]domain.SearchResult, int, error) {
	ftsQuery := buildFTSQuery(query)
	if ftsQuery == "" {
		return nil, 0, nil
	}

	rows, err := r.db.QueryContext(ctx, `
		SELECT f.name, f.path, f.is_dir
		FROM (
			SELECT rowid AS id, bm25(file_search) AS score
			FROM file_search WHERE file_search MATCH ? LIMIT ?
		) s
		JOIN files f ON f.id = s.id
		ORDER BY s.score
		LIMIT ?`, ftsQuery, maxRanked, limit)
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

	if len(results) < limit {
		return results, len(results), nil
	}
	var total int
	err = r.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM file_search WHERE file_search MATCH ?", ftsQuery).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	return results, total, nil
}

// StaleIDs returns the rows last written before olderThan, except those seen reports
func (r *SearchRepo) StaleIDs(olderThan int64, seen func(id int64) bool) ([]int64, error) {
	rows, err := r.db.Query("SELECT id FROM files WHERE indexed_at < ?", olderThan)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if !seen(id) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// DeleteStale deletes the given rows, sparing any written since olderThan
func (r *SearchRepo) DeleteStale(ids []int64, olderThan int64) (int64, error) {
	args := make([]any, 0, len(ids)+1)
	args = append(args, olderThan)
	for _, id := range ids {
		args = append(args, id)
	}
	res, err := r.db.Exec("DELETE FROM files WHERE indexed_at < ? AND id IN (?"+strings.Repeat(",?", len(ids)-1)+")", args...)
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
