package mods

import (
	"bufio"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/jonasthim/valheim-server-ui/internal/domain"
	_ "modernc.org/sqlite"
)

//go:embed thunderstore_index.sql
var indexSchema string

func openIndex(path string, readOnly bool) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve registry cache path: %w", err)
	}
	dsn := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=rw"}
	if readOnly {
		// Published snapshots never change in place. Readers hold the cache
		// read lock through Close so a refresh can't replace an open file.
		dsn.RawQuery = "mode=ro&immutable=1"
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open registry cache: %w", err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (t *Thunderstore) loadCache(ctx context.Context) error {
	if _, err := os.Stat(t.indexPath()); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("stat registry cache: %w", err)
	}
	db, err := openIndex(t.indexPath(), true)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	var timestamp string
	if err := db.QueryRowContext(ctx, `SELECT updated_at FROM metadata`).Scan(&timestamp); err != nil {
		return fmt.Errorf("read registry cache timestamp: %w", err)
	}
	updated, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return fmt.Errorf("parse registry cache timestamp: %w", err)
	}
	t.updatedAt = updated.UTC()
	return nil
}

func (t *Thunderstore) replaceIndex(ctx context.Context, body io.Reader, updated time.Time) (int, error) {
	if err := os.MkdirAll(t.cacheDir, 0o750); err != nil {
		return 0, fmt.Errorf("create registry cache dir: %w", err)
	}
	f, err := os.CreateTemp(t.cacheDir, ".index-*.sqlite")
	if err != nil {
		return 0, fmt.Errorf("create temporary registry cache: %w", err)
	}
	path := f.Name()
	defer func() { _ = os.Remove(path) }()
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("close temporary registry cache: %w", err)
	}
	count, err := buildIndex(ctx, path, body, updated)
	if err != nil {
		return 0, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := os.Rename(path, t.indexPath()); err != nil {
		return 0, fmt.Errorf("publish registry cache: %w", err)
	}
	t.updatedAt = updated
	return count, nil
}

func buildIndex(ctx context.Context, path string, body io.Reader, updated time.Time) (count int, err error) {
	db, err := openIndex(path, false)
	if err != nil {
		return 0, err
	}
	defer func() {
		if closeErr := db.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close registry cache: %w", closeErr)
		}
	}()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin registry import: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, indexSchema); err != nil {
		return 0, fmt.Errorf("create registry cache schema: %w", err)
	}
	pkg, err := tx.PrepareContext(ctx, `INSERT INTO packages VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare registry package import: %w", err)
	}
	versions, err := tx.PrepareContext(ctx, `INSERT INTO versions VALUES (?, ?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare registry version import: %w", err)
	}
	category, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO categories VALUES (?, ?, ?)`)
	if err != nil {
		return 0, fmt.Errorf("prepare registry category import: %w", err)
	}
	count, err = streamIndex(ctx, body, func(id int, p rawPackage) error {
		summary := summaryFrom(p)
		data, err := json.Marshal(summary)
		if err != nil {
			return fmt.Errorf("encode registry package summary: %w", err)
		}
		latest := sql.NullString{String: summary.LatestVersion, Valid: len(p.Versions) != 0}
		// A fixed-width UTC timestamp preserves chronological order in SQLite.
		if _, err := pkg.ExecContext(ctx, id, strings.ToLower(p.FullName), strings.ToLower(p.Owner+"-"+p.Name),
			strings.ToLower(p.Name), strings.ToLower(p.Owner), strings.ToLower(summary.Description),
			p.RatingScore, summary.TotalDownloads, p.DateUpdated.UTC().Format("2006-01-02T15:04:05.000000000"),
			p.IsDeprecated, latest, data); err != nil {
			return fmt.Errorf("insert registry package: %w", err)
		}
		payload, err := json.Marshal(p.Versions)
		if err != nil {
			return fmt.Errorf("encode registry versions: %w", err)
		}
		if _, err := versions.ExecContext(ctx, id, payload); err != nil {
			return fmt.Errorf("insert registry versions: %w", err)
		}
		for _, name := range p.Categories {
			if _, err := category.ExecContext(ctx, id, name, foldCategory(name)); err != nil {
				return fmt.Errorf("insert registry category: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO metadata VALUES (?)`, updated.Format(time.RFC3339Nano)); err != nil {
		return 0, fmt.Errorf("write registry cache timestamp: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit registry cache: %w", err)
	}
	return count, nil
}

func streamIndex(ctx context.Context, body io.Reader, insert func(int, rawPackage) error) (count int, err error) {
	// Cap decompressed input without buffering the entire response in memory.
	limited := &io.LimitedReader{R: body, N: maxIndexBytes + 1}
	defer func() {
		if limited.N == 0 {
			err = domain.Ef(domain.CodeUpstreamError, "thunderstore index exceeds %d bytes", maxIndexBytes)
		}
	}()
	dec := json.NewDecoder(limited)
	token, err := dec.Token()
	if err != nil {
		return 0, domain.Wrap(domain.CodeUpstreamError, "read thunderstore index", err)
	}
	if token != json.Delim('[') {
		return 0, domain.E(domain.CodeUpstreamError, "thunderstore index must be a JSON array")
	}
	for dec.More() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var p rawPackage
		if err := dec.Decode(&p); err != nil {
			return 0, domain.Wrap(domain.CodeUpstreamError, "parse thunderstore package", err)
		}
		count++
		if err := insert(count, p); err != nil {
			return 0, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return 0, domain.Wrap(domain.CodeUpstreamError, "finish thunderstore index", err)
	}
	// Drain trailing whitespace to validate the input and any gzip checksum.
	// Don't decode another value, which could buffer an arbitrarily large token.
	rest := bufio.NewReader(io.MultiReader(dec.Buffered(), limited))
	for {
		b, err := rest.ReadByte()
		if errors.Is(err, io.EOF) {
			return count, nil
		}
		if err != nil {
			return 0, domain.Wrap(domain.CodeUpstreamError, "finish reading thunderstore index", err)
		}
		switch b {
		case ' ', '\t', '\r', '\n':
		default:
			return 0, domain.E(domain.CodeUpstreamError, "unexpected data after thunderstore index")
		}
	}
}

// foldCategory uses the same Unicode equivalence classes as strings.EqualFold.
func foldCategory(s string) string {
	return strings.Map(func(r rune) rune {
		canonical := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			canonical = min(canonical, next)
		}
		return canonical
	}, s)
}

func summaryFrom(p rawPackage) domain.PackageSummary {
	summary := domain.PackageSummary{
		Owner: p.Owner, Name: p.Name, FullName: p.FullName, PackageURL: p.PackageURL,
		RatingScore: p.RatingScore, IsDeprecated: p.IsDeprecated, IsPinned: p.IsPinned,
		Categories: append([]string{}, p.Categories...), DateUpdated: p.DateUpdated,
	}
	if len(p.Versions) != 0 {
		v := p.Versions[0]
		summary.Description, summary.IconURL, summary.LatestVersion = v.Description, v.Icon, v.VersionNumber
	}
	for _, v := range p.Versions {
		summary.TotalDownloads += v.Downloads
	}
	return summary
}
