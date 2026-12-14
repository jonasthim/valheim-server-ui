package mods

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jonasthim/valheim-server-ui/internal/domain"
)

// readIndex pins one snapshot for the entire read, including paged searches
// that issue separate count and result queries. No SQLite cache is kept idle.
func (t *Thunderstore) readIndex(ctx context.Context, read func(*sql.DB, time.Time) error) error {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.updatedAt.IsZero() {
		return nil
	}
	db, err := openIndex(t.indexPath(), true)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return read(db, t.updatedAt)
}

// Categories returns every distinct category across the index, sorted.
func (t *Thunderstore) Categories(ctx context.Context) ([]string, error) {
	out := []string{}
	err := t.readIndex(ctx, func(db *sql.DB, _ time.Time) error {
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT name FROM categories ORDER BY name`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			out = append(out, name)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("read registry categories: %w", err)
	}
	return out, nil
}

// Search returns a page of summaries without loading package version history.
func (t *Thunderstore) Search(ctx context.Context, q domain.PackageSearch) (*domain.PackageSearchResult, error) {
	page := min(max(q.Page, 1), maxPage)
	pageSize := min(q.PageSize, maxPageSize)
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	result := &domain.PackageSearchResult{Page: page, PageSize: pageSize, Packages: []domain.PackageSummary{}}
	where := ` WHERE 1=1`
	var args []any
	if !q.IncludeDeprecated {
		where += ` AND NOT deprecated`
	}
	if q.Category != "" {
		where += ` AND EXISTS (SELECT 1 FROM categories WHERE package_id = packages.id AND folded = ?)`
		args = append(args, foldCategory(q.Category))
	}
	if query := strings.ToLower(strings.TrimSpace(q.Query)); query != "" {
		where += ` AND (instr(full_name, ?) OR instr(name, ?) OR instr(owner, ?) OR instr(description, ?))`
		args = append(args, query, query, query, query)
	}
	order := `rating DESC`
	switch q.Sort {
	case "downloads":
		order = `downloads DESC`
	case "updated":
		order = `updated DESC`
	case "name":
		order = `name`
	}
	order += `, full_name, id`

	err := t.readIndex(ctx, func(db *sql.DB, updated time.Time) error {
		result.IndexUpdatedAt = updated
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM packages`+where, args...).Scan(&result.Total); err != nil {
			return err
		}
		offset := (page - 1) * pageSize
		if offset >= result.Total {
			return nil
		}
		// Sort only IDs and sort keys before pagination, not the summaries.
		rows, err := db.QueryContext(ctx, `SELECT summary FROM packages WHERE id IN (
			SELECT id FROM packages`+where+` ORDER BY `+order+` LIMIT ? OFFSET ?
		) ORDER BY `+order, append(args, pageSize, offset)...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var data []byte
			if err := rows.Scan(&data); err != nil {
				return err
			}
			var summary domain.PackageSummary
			if err := json.Unmarshal(data, &summary); err != nil {
				return err
			}
			result.Packages = append(result.Packages, summary)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("search registry cache: %w", err)
	}
	return result, nil
}

// The last matching entry wins, as in the original index keyed by both names.
const packageIDLookup = `SELECT id FROM packages WHERE full_name = ?1 OR owner_name = ?1 ORDER BY id DESC LIMIT 1`

// Package returns the full detail (all versions) for owner/name.
func (t *Thunderstore) Package(ctx context.Context, owner, name string) (*domain.Package, error) {
	var result *domain.Package
	err := t.readIndex(ctx, func(db *sql.DB, _ time.Time) error {
		var summary, versions []byte
		err := db.QueryRowContext(ctx, `SELECT summary, payload FROM packages JOIN versions ON package_id = id WHERE id = (`+packageIDLookup+`)`,
			strings.ToLower(owner+"-"+name)).Scan(&summary, &versions)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		pkg := &domain.Package{Versions: []domain.PackageVersion{}}
		if err := json.Unmarshal(summary, &pkg.PackageSummary); err != nil {
			return err
		}
		var raw []rawVersion
		if err := json.Unmarshal(versions, &raw); err != nil {
			return err
		}
		if len(raw) != 0 {
			pkg.WebsiteURL = raw[0].WebsiteURL
		}
		for _, v := range raw {
			pkg.Versions = append(pkg.Versions, domain.PackageVersion{
				Version: v.VersionNumber, Description: v.Description, DownloadURL: v.DownloadURL,
				Dependencies: append([]string(nil), v.Dependencies...), Downloads: v.Downloads, FileSize: v.FileSize, DateCreated: v.DateCreated,
			})
		}
		result = pkg
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read registry package: %w", err)
	}
	if result == nil {
		return nil, domain.Ef(domain.CodePackageNotFound, "package %s-%s not found", owner, name)
	}
	return result, nil
}

// LatestVersion returns the newest version number for owner-name, or false
// when there is no cached version to offer.
func (t *Thunderstore) LatestVersion(ctx context.Context, owner, name string) (string, bool) {
	var version sql.NullString
	err := t.readIndex(ctx, func(db *sql.DB, _ time.Time) error {
		err := db.QueryRowContext(ctx, `SELECT latest FROM packages WHERE id = (`+packageIDLookup+`)`,
			strings.ToLower(owner+"-"+name)).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		t.log.Warn("registry: read latest version", "registry", t.id, "err", err)
		return "", false
	}
	return version.String, version.Valid
}

// versionEntry reads only the requested package's version history.
func (t *Thunderstore) versionEntry(ctx context.Context, owner, name, version string) (rawVersion, bool, error) {
	var payload []byte
	err := t.readIndex(ctx, func(db *sql.DB, _ time.Time) error {
		err := db.QueryRowContext(ctx, `SELECT payload FROM versions WHERE package_id = (`+packageIDLookup+`)`,
			strings.ToLower(owner+"-"+name)).Scan(&payload)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return rawVersion{}, false, fmt.Errorf("read registry versions: %w", err)
	}
	if payload != nil {
		var versions []rawVersion
		if err := json.Unmarshal(payload, &versions); err != nil {
			return rawVersion{}, false, fmt.Errorf("decode registry versions: %w", err)
		}
		for _, v := range versions {
			if v.VersionNumber == version {
				return v, true, nil
			}
		}
	}
	return rawVersion{}, false, nil
}
