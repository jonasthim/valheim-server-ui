// Package mods implements api.ModService and api.ThunderstoreService:
// BepInEx install/enable, the Thunderstore package index client and cache,
// dependency resolution, package extraction/enable/disable/uninstall, and the
// BepInEx .cfg editor. See docs/ARCHITECTURE.md §12.
package mods

import (
	"compress/gzip"
	"context"

	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"strings"
	"sync"
	"time"

	"github.com/jonasthim/valheim-server-ui/internal/domain"
)

// downloadURLFormat builds the canonical Thunderstore download URL for one
// package version (ARCHITECTURE.md §12); the index's own download_url is
// preferred when present, this is the fallback. Hexium always ships a
// download_url so it needs no format fallback.
const downloadURLFormat = "https://thunderstore.io/package/download/%s/%s/%s/"

// defaultPageSize / maxPageSize bound PackageSearch.PageSize (openapi.yaml
// /thunderstore/packages).
const (
	defaultPageSize = 50
	maxPageSize     = 100
)

// minRetryInterval is the minimum wait before retrying a failed background
// refresh, so a persistently unreachable Thunderstore does not hot-loop.
const minRetryInterval = time.Minute

// rawVersion is one entry of a package's "versions" array in the Thunderstore
// v1 index response.
type rawVersion struct {
	Name          string    `json:"name"`
	FullName      string    `json:"full_name"`
	Description   string    `json:"description"`
	Icon          string    `json:"icon"`
	VersionNumber string    `json:"version_number"`
	Dependencies  []string  `json:"dependencies"`
	DownloadURL   string    `json:"download_url"`
	Downloads     int64     `json:"downloads"`
	DateCreated   time.Time `json:"date_created"`
	WebsiteURL    string    `json:"website_url"`
	IsActive      bool      `json:"is_active"`
	UUID4         string    `json:"uuid4"`
	FileSize      int64     `json:"file_size"`
}

// rawPackage is one entry of the Thunderstore v1 index response. versions[0]
// is always the latest.
type rawPackage struct {
	Name           string       `json:"name"`
	FullName       string       `json:"full_name"`
	Owner          string       `json:"owner"`
	PackageURL     string       `json:"package_url"`
	DateCreated    time.Time    `json:"date_created"`
	DateUpdated    time.Time    `json:"date_updated"`
	UUID4          string       `json:"uuid4"`
	RatingScore    int          `json:"rating_score"`
	IsPinned       bool         `json:"is_pinned"`
	IsDeprecated   bool         `json:"is_deprecated"`
	HasNSFWContent bool         `json:"has_nsfw_content"`
	Categories     []string     `json:"categories"`
	Versions       []rawVersion `json:"versions"`
}

// Thunderstore is a cached client for one Thunderstore-compatible package
// registry (Thunderstore or Hexium; both expose the identical v1 package
// API). All network access goes through the injected *http.Client so tests
// can use httptest without touching the real registry.
type Thunderstore struct {
	id            string   // registry id, e.g. "thunderstore" / "hexium"
	name          string   // human-facing name
	indexURL      string   // v1 package index URL
	downloadHosts []string // hosts a package download may be fetched from
	downloadFmt   string   // fallback download-URL format (empty = require the index's download_url)

	http      *http.Client
	cacheDir  string // <data>/cache/registries/<id>
	refresh   func() time.Duration
	userAgent string
	log       *slog.Logger

	mu        sync.RWMutex
	updatedAt time.Time

	refreshMu sync.Mutex

	retryMu     sync.Mutex
	nextAttempt time.Time
}

// NewThunderstore constructs a client for the registry identified by id/name,
// fetching from indexURL and only ever downloading packages from
// downloadHosts (host-suffix match; required because Hexium serves zips from
// cdn.hexium.gg, not its index host). It loads any cached index from disk
// (<cacheDir>/registries/<id>/index.sqlite). A missing or corrupt
// cache is not an error: the client starts empty and Refresh (called by the
// caller's background loop, see Run) populates it. refresh reports the
// desired refresh interval (e.g. from settings.thunderstore.index_refresh_hours)
// and may change at runtime.
func NewThunderstore(id, name, indexURL string, downloadHosts []string, httpClient *http.Client, cacheDir string, refresh func() time.Duration, userAgent string, log *slog.Logger) *Thunderstore {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if refresh == nil {
		refresh = func() time.Duration { return 6 * time.Hour }
	}
	if log == nil {
		log = slog.Default()
	}
	t := &Thunderstore{
		id:            id,
		name:          name,
		indexURL:      indexURL,
		downloadHosts: downloadHosts,
		http:          httpClient,
		cacheDir:      filepath.Join(cacheDir, "registries", id),
		refresh:       refresh,
		userAgent:     userAgent,
		log:           log,
	}
	// Thunderstore is the only registry whose download URLs follow a
	// well-known format; Hexium always supplies download_url in the index.
	if id == domain.RegistryThunderstoreID {
		t.downloadFmt = downloadURLFormat
	}
	if err := t.loadCache(context.Background()); err != nil {
		log.Warn("registry: load cache", "registry", id, "err", err)
	}
	return t
}

// ID returns the registry's stable id ("thunderstore" / "hexium").
func (t *Thunderstore) ID() string { return t.id }

// Name returns the registry's human-facing name.
func (t *Thunderstore) Name() string { return t.name }

// IndexURL returns the v1 package index URL this client fetches.
func (t *Thunderstore) IndexURL() string { return t.indexURL }

func (t *Thunderstore) indexPath() string { return filepath.Join(t.cacheDir, "index.sqlite") }
func (t *Thunderstore) pkgsDir() string   { return filepath.Join(t.cacheDir, "pkgs") }

// Refresh streams the index into a new database. Readers continue to use the
// previous cache until the replacement has been validated and committed.
func (t *Thunderstore) Refresh(ctx context.Context) (err error) {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			t.recordFailure()
		}
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.indexURL, nil)
	if err != nil {
		return fmt.Errorf("%s: build request: %w", t.id, err)
	}
	req.Header.Set("User-Agent", t.userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := t.http.Do(req)
	if err != nil {
		return domain.Wrap(domain.CodeUpstreamError, "fetch thunderstore index", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return domain.Ef(domain.CodeUpstreamError, "thunderstore index request failed: %s", resp.Status)
	}

	body := io.Reader(resp.Body)
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return domain.Wrap(domain.CodeUpstreamError, "decompress thunderstore index", err)
		}
		defer func() { _ = gz.Close() }()
		body = gz
	}

	count, err := t.replaceIndex(ctx, body, time.Now().UTC())
	if err != nil {
		return err
	}
	t.retryMu.Lock()
	t.nextAttempt = time.Time{}
	t.retryMu.Unlock()
	t.log.Info("registry: index refreshed", "registry", t.id, "packages", count)
	return nil
}

func (t *Thunderstore) recordFailure() {
	t.retryMu.Lock()
	t.nextAttempt = time.Now().Add(minRetryInterval)
	t.retryMu.Unlock()
}

// Run refreshes the index once immediately if the cache is missing or stale,
// then loops, refreshing whenever the cached index is older than
// t.refresh(), until ctx is cancelled. Intended to run on its own goroutine
// (started by wireMods).
func (t *Thunderstore) Run(ctx context.Context) {
	for {
		wait := time.Until(t.dueAt())
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := t.Refresh(ctx); err != nil {
			t.log.Warn("registry: background refresh failed", "registry", t.id, "err", err)
		}
	}
}

func (t *Thunderstore) dueAt() time.Time {
	t.retryMu.Lock()
	retry := t.nextAttempt
	t.retryMu.Unlock()
	if !retry.IsZero() {
		return retry
	}
	t.mu.RLock()
	updated := t.updatedAt
	t.mu.RUnlock()
	if updated.IsZero() {
		return time.Now()
	}
	return updated.Add(t.refresh())
}

// IndexUpdatedAt returns the timestamp of the last successful refresh (zero
// if the index has never been loaded).
func (t *Thunderstore) IndexUpdatedAt() time.Time {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.updatedAt
}

// Download fetches (or reuses a cached copy of) owner/name@version's zip and
// returns its path on disk.
func (t *Thunderstore) Download(ctx context.Context, owner, name, version string) (string, error) {
	if err := validateSlug(owner); err != nil {
		return "", fmt.Errorf("owner: %w", err)
	}
	if err := validateSlug(name); err != nil {
		return "", fmt.Errorf("name: %w", err)
	}
	if version == "" {
		return "", domain.E(domain.CodeValidationFailed, "version is required")
	}
	if err := validateVersionString(version); err != nil {
		return "", fmt.Errorf("version: %w", err)
	}

	dest := filepath.Join(t.pkgsDir(), fmt.Sprintf("%s-%s-%s.zip", owner, name, version))
	if fi, err := os.Stat(dest); err == nil && fi.Size() > 0 {
		if verifyZip(dest) == nil {
			return dest, nil
		}
	}

	var url string
	if t.downloadFmt != "" {
		url = fmt.Sprintf(t.downloadFmt, owner, name, version)
	}
	var expectedSize int64
	v, ok, err := t.versionEntry(ctx, owner, name, version)
	if err != nil {
		return "", err
	}
	if ok {
		if v.DownloadURL != "" {
			url = v.DownloadURL
		}
		expectedSize = v.FileSize
	}
	if url == "" {
		return "", domain.Ef(domain.CodeUpstreamError, "%s: no download URL for %s-%s@%s", t.id, owner, name, version)
	}
	// The index is data from a third party: only fetch from the registry's own
	// hosts over TLS, on every redirect hop, and never more than the declared
	// size.
	if err := t.checkDownloadURL(url); err != nil {
		return "", err
	}

	if err := os.MkdirAll(t.pkgsDir(), 0o750); err != nil {
		return "", fmt.Errorf("create package cache dir: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build download request: %w", err)
	}
	req.Header.Set("User-Agent", t.userAgent)

	client := *t.http // shallow copy so the redirect policy is per download
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return t.checkDownloadURL(req.URL.String())
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", domain.Wrap(domain.CodeUpstreamError, "download package", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", domain.Ef(domain.CodeUpstreamError, "download %s-%s@%s failed: %s", owner, name, version, resp.Status)
	}
	limit := int64(maxPackageBytes)
	if expectedSize > 0 && expectedSize < limit {
		limit = expectedSize
	}

	tmp, err := os.CreateTemp(t.pkgsDir(), "download-*.zip.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp download file: %w", err)
	}
	tmpPath := tmp.Name()
	written, copyErr := io.Copy(tmp, io.LimitReader(resp.Body, limit+1))
	if copyErr == nil && written > limit {
		copyErr = fmt.Errorf("package larger than the allowed %d bytes", limit)
	}
	closeErr := tmp.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return "", domain.Wrap(domain.CodeUpstreamError, "save downloaded package", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("close temp download file: %w", closeErr)
	}
	if err := verifyZip(tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", domain.Wrap(domain.CodeUpstreamError, "downloaded package is not a valid zip", err)
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("finalize downloaded package: %w", err)
	}
	return dest, nil
}

// maxIndexBytes caps the decompressed registry index read (the real index is
// tens of MB); it bounds memory against a hostile or gzip-bombed mirror.
const maxIndexBytes = 256 << 20

// maxPackageBytes caps a single Thunderstore package download when the index
// does not declare a size (Valheim packs are a few hundred MB at most).
const maxPackageBytes = 512 << 20

// isAllowedDownloadHost reports whether host is one of this registry's
// download hosts, matching the host itself or any subdomain of it (so
// "hexium.gg" allows "cdn.hexium.gg").
func (t *Thunderstore) isAllowedDownloadHost(host string) bool {
	host = strings.ToLower(host)
	for _, h := range t.downloadHosts {
		h = strings.ToLower(h)
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// checkDownloadURL enforces https + one of the registry's own hosts for
// package downloads (including every redirect hop), so a poisoned index
// cannot make the manager fetch from an arbitrary address.
func (t *Thunderstore) checkDownloadURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return domain.Ef(domain.CodeUpstreamError, "invalid package download URL %q", raw)
	}
	if u.Scheme != "https" || !t.isAllowedDownloadHost(u.Hostname()) {
		return domain.Ef(domain.CodeUpstreamError, "refusing package download from %q: not an allowed host for the %s registry", u.Host, t.id)
	}
	return nil
}

// validateVersionString accepts Thunderstore version numbers (digits and
// dots, optionally a short suffix) so a version can never shape a cache path.
func validateVersionString(v string) error {
	if len(v) > 64 {
		return domain.E(domain.CodeValidationFailed, "too long")
	}
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '.', r == '-', r == '_':
		default:
			return domain.E(domain.CodeValidationFailed, "must contain only letters, digits, dots, dashes and underscores")
		}
	}
	return nil
}

// maxPage bounds the page number so (page-1)*pageSize cannot overflow.
const maxPage = 1_000_000
