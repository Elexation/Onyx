ALTER TABLE file_versions ADD COLUMN trash_id TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_file_versions_trash ON file_versions(trash_id) WHERE trash_id <> '';
-- Items trashed before versions were tied to trash items
ALTER TABLE trash_items ADD COLUMN legacy INTEGER NOT NULL DEFAULT 0;
UPDATE trash_items SET legacy = 1;
