CREATE TABLE metadata (updated_at TEXT NOT NULL);
CREATE TABLE packages (
    id INTEGER PRIMARY KEY, full_name TEXT NOT NULL, owner_name TEXT NOT NULL,
    name TEXT NOT NULL, owner TEXT NOT NULL, description TEXT NOT NULL,
    rating INTEGER NOT NULL, downloads INTEGER NOT NULL, updated TEXT NOT NULL,
    deprecated INTEGER NOT NULL, latest TEXT, summary BLOB NOT NULL
);
CREATE INDEX packages_full_name ON packages(full_name);
CREATE INDEX packages_owner_name ON packages(owner_name);
CREATE TABLE versions (package_id INTEGER PRIMARY KEY, payload BLOB NOT NULL);
CREATE TABLE categories (
    package_id INTEGER NOT NULL, name TEXT NOT NULL, folded TEXT NOT NULL,
    PRIMARY KEY (package_id, name)
) WITHOUT ROWID;
