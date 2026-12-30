package database

import (
	"database/sql"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Elexation/onyx/internal/domain"
)

type VersionRepo struct {
	db *sql.DB
}

func NewVersionRepo(db *sql.DB) *VersionRepo {
	return &VersionRepo{db: db}
}

func (r *VersionRepo) Insert(v *domain.FileVersion) error {
	res, err := r.db.Exec(
		"INSERT INTO file_versions (file_path, version_path, created_at, size, trash_id) VALUES (?, ?, ?, ?, ?)",
		v.FilePath, v.VersionPath, v.CreatedAt, v.Size, v.TrashID,
	)
	if err != nil {
		return fmt.Errorf("insert file version: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("last insert id: %w", err)
	}
	v.ID = id
	return nil
}

func (r *VersionRepo) GetByID(id int64) (*domain.FileVersion, error) {
	v := &domain.FileVersion{}
	err := r.db.QueryRow(
		"SELECT id, file_path, version_path, created_at, size, trash_id FROM file_versions WHERE id = ?",
		id,
	).Scan(&v.ID, &v.FilePath, &v.VersionPath, &v.CreatedAt, &v.Size, &v.TrashID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get file version: %w", err)
	}
	return v, nil
}

func (r *VersionRepo) ListByPath(filePath string) ([]domain.FileVersion, error) {
	rows, err := r.db.Query(
		"SELECT id, file_path, version_path, created_at, size, trash_id FROM file_versions WHERE file_path = ? AND trash_id = '' ORDER BY created_at DESC, id DESC",
		filePath,
	)
	if err != nil {
		return nil, fmt.Errorf("list versions for path: %w", err)
	}
	defer rows.Close()
	return scanVersions(rows)
}

func (r *VersionRepo) CountByPath(filePath string) (int, error) {
	var count int
	err := r.db.QueryRow("SELECT COUNT(*) FROM file_versions WHERE file_path = ? AND trash_id = ''", filePath).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count versions for path: %w", err)
	}
	return count, nil
}

func (r *VersionRepo) Delete(id int64) error {
	_, err := r.db.Exec("DELETE FROM file_versions WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("delete file version: %w", err)
	}
	return nil
}

func (r *VersionRepo) ListAllPaths() ([]string, error) {
	rows, err := r.db.Query("SELECT DISTINCT file_path FROM file_versions WHERE trash_id = ''")
	if err != nil {
		return nil, fmt.Errorf("list version paths: %w", err)
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan path: %w", err)
		}
		paths = append(paths, p)
	}
	return paths, rows.Err()
}

func (r *VersionRepo) TotalSize() (int64, error) {
	var total sql.NullInt64
	err := r.db.QueryRow("SELECT SUM(size) FROM file_versions").Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("total version size: %w", err)
	}
	if !total.Valid {
		return 0, nil
	}
	return total.Int64, nil
}

func (r *VersionRepo) Count() (int64, error) {
	var n int64
	err := r.db.QueryRow("SELECT COUNT(*) FROM file_versions").Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count versions: %w", err)
	}
	return n, nil
}

func (r *VersionRepo) ListOldestFirst() ([]domain.FileVersion, error) {
	rows, err := r.db.Query(
		"SELECT id, file_path, version_path, created_at, size, trash_id FROM file_versions ORDER BY created_at ASC, id ASC",
	)
	if err != nil {
		return nil, fmt.Errorf("list versions oldest first: %w", err)
	}
	defer rows.Close()
	return scanVersions(rows)
}

// RenameFile points a renamed or moved file's versions at newPath. The stored
// copies stay where they are.
func (r *VersionRepo) RenameFile(oldPath, newPath string) error {
	_, err := r.db.Exec("UPDATE file_versions SET file_path = ? WHERE file_path = ? AND trash_id = ''", newPath, oldPath)
	if err != nil {
		return fmt.Errorf("rename file versions: %w", err)
	}
	return nil
}

// RenameDir points the versions of every file inside oldDir at newDir. Both
// args are leading-slash data-relative dir paths.
func (r *VersionRepo) RenameDir(oldDir, newDir string) error {
	return rewriteDir(r.db, oldDir, newDir, "", "")
}

// MarkTrashed ties the live versions at p, and inside it for a folder, to a trash item. Leaves out versions that may
// belong to a legacy item from the same path, since no record says whose they are.
func (r *VersionRepo) MarkTrashed(p string, isDir bool, trashID string) error {
	where, args := "file_path = ?", []any{trashID, p}
	if isDir {
		lo, hi := childRange(p)
		where, args = "file_path >= ? AND file_path < ?", []any{trashID, lo, hi}
	}
	_, err := r.db.Exec(`UPDATE file_versions SET trash_id = ? WHERE `+where+` AND trash_id = '' AND NOT EXISTS (
		SELECT 1 FROM trash_items t
		WHERE t.legacy = 1 AND t.deleted_at >= file_versions.created_at
		AND (t.original_path = file_versions.file_path
			OR (t.is_dir = 1 AND file_versions.file_path >= t.original_path || '/' AND file_versions.file_path < t.original_path || '0'))
	)`, args...)
	if err != nil {
		return fmt.Errorf("mark versions trashed: %w", err)
	}
	return nil
}

// unmarkTrashed gives a trash item's versions back to the restored path
func unmarkTrashed(db execer, oldPath, newPath string, isDir bool, trashID string) error {
	if isDir {
		return rewriteDir(db, oldPath, newPath, trashID, "")
	}
	_, err := db.Exec("UPDATE file_versions SET file_path = ?, trash_id = '' WHERE trash_id = ?", newPath, trashID)
	if err != nil {
		return fmt.Errorf("unmark trashed versions: %w", err)
	}
	return nil
}

// ListByTrashID returns the versions that left with a trash item
func (r *VersionRepo) ListByTrashID(trashID string) ([]domain.FileVersion, error) {
	rows, err := r.db.Query(
		"SELECT id, file_path, version_path, created_at, size, trash_id FROM file_versions WHERE trash_id = ?",
		trashID,
	)
	if err != nil {
		return nil, fmt.Errorf("list trashed versions: %w", err)
	}
	defer rows.Close()
	return scanVersions(rows)
}

// execer is a database or a transaction
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func rewriteDir(db execer, oldDir, newDir, oldTrashID, newTrashID string) error {
	oldPrefix := strings.TrimSuffix(oldDir, "/") + "/"
	newPrefix := strings.TrimSuffix(newDir, "/") + "/"
	lo, hi := childRange(oldPrefix)
	_, err := db.Exec(
		`UPDATE file_versions
		 SET file_path = ? || substr(file_path, ?), trash_id = ?
		 WHERE file_path >= ? AND file_path < ? AND trash_id = ?`,
		newPrefix, utf8.RuneCountInString(oldPrefix)+1, newTrashID, lo, hi, oldTrashID,
	)
	if err != nil {
		return fmt.Errorf("rewrite dir versions: %w", err)
	}
	return nil
}

// ListUnderDir returns the versions of every file inside dir, at any depth
func (r *VersionRepo) ListUnderDir(dir string) ([]domain.FileVersion, error) {
	lo, hi := childRange(dir)
	rows, err := r.db.Query(
		"SELECT id, file_path, version_path, created_at, size, trash_id FROM file_versions WHERE file_path >= ? AND file_path < ? AND trash_id = ''",
		lo, hi,
	)
	if err != nil {
		return nil, fmt.Errorf("list versions under dir: %w", err)
	}
	defer rows.Close()
	return scanVersions(rows)
}

func scanVersions(rows *sql.Rows) ([]domain.FileVersion, error) {
	versions := make([]domain.FileVersion, 0)
	for rows.Next() {
		var v domain.FileVersion
		if err := rows.Scan(&v.ID, &v.FilePath, &v.VersionPath, &v.CreatedAt, &v.Size, &v.TrashID); err != nil {
			return nil, fmt.Errorf("scan version: %w", err)
		}
		versions = append(versions, v)
	}
	return versions, rows.Err()
}
