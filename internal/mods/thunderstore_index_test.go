package mods

import (
	"bytes"
	"compress/gzip"

	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jonasthim/valheim-server-ui/internal/domain"
)

type indexRoundTripper func(*http.Request) (*http.Response, error)

func (rt indexRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req) }

func TestThunderstore_FailedRefreshPreservesSnapshot(t *testing.T) {
	newIndex := `[{"owner":"New","name":"Mod","full_name":"New-Mod"}]`
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(gz, newIndex); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	compressed.Bytes()[compressed.Len()-8] ^= 1 // Corrupt the CRC, not the JSON payload.

	for _, tc := range []struct{ name, body, encoding string }{
		{"truncated array", strings.TrimSuffix(newIndex, "]"), ""},
		{"trailing input", newIndex + " {}", ""},
		{"bad gzip checksum", compressed.String(), "gzip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: indexRoundTripper(func(*http.Request) (*http.Response, error) {
				h := make(http.Header)
				h.Set("Content-Encoding", tc.encoding)
				return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			root := t.TempDir()
			ts := newThunderstoreClient(client, root, nil, "test", nil)
			updated := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			if _, err := ts.replaceIndex(t.Context(), strings.NewReader(`[{"owner":"Old","name":"Mod","full_name":"Old-Mod"}]`), updated); err != nil {
				t.Fatal(err)
			}
			if err := ts.Refresh(t.Context()); err == nil || domain.AsError(err).Code != domain.CodeUpstreamError {
				t.Fatalf("Refresh = %v; want upstream error", err)
			}
			for _, reader := range []*Thunderstore{ts, newThunderstoreClient(nil, root, nil, "test", nil)} {
				res, err := reader.Search(t.Context(), domain.PackageSearch{})
				if err != nil {
					t.Fatal(err)
				}
				assertOrder(t, res.Packages, []string{"Old-Mod"})
				if res.Total != 1 || !res.IndexUpdatedAt.Equal(updated) {
					t.Fatalf("failed refresh changed the cache: %+v", res)
				}
			}
			entries, err := os.ReadDir(ts.cacheDir)
			if err != nil || len(entries) != 1 || entries[0].Name() != "index.sqlite" {
				t.Fatalf("expected only the published cache; got %v, %v", entries, err)
			}
		})
	}
}

func TestThunderstore_ReadsPreviousSnapshotDuringRefresh(t *testing.T) {
	started := make(chan struct{})
	r, w := io.Pipe()
	timer := time.AfterFunc(5*time.Second, func() { _ = w.CloseWithError(os.ErrDeadlineExceeded) })
	defer timer.Stop()
	t.Cleanup(func() { _ = w.Close() })
	ts := seedClient(t, domain.RegistryThunderstoreID, onePkg("Old", "Mod", "1.0.0"))
	// Stream one complete package, then pause before the closing array token.
	ts.http = &http.Client{Transport: indexRoundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: r}, nil
	})}
	done := make(chan error, 1)
	go func() { done <- ts.Refresh(t.Context()) }()
	go func() {
		_, _ = io.WriteString(w, `[{"owner":"New","name":"Mod","full_name":"New-Mod"} `)
		close(started)
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("refresh finished before the complete index: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("refresh did not start reading the index")
	}
	old, err := ts.Search(t.Context(), domain.PackageSearch{})
	if err != nil {
		t.Fatal(err)
	}
	assertOrder(t, old.Packages, []string{"Old-Mod"})
	if _, err := io.WriteString(w, "]"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	updated, err := ts.Search(t.Context(), domain.PackageSearch{})
	if err != nil {
		t.Fatal(err)
	}
	assertOrder(t, updated.Packages, []string{"New-Mod"})
}

func TestThunderstore_DiskSearch(t *testing.T) {
	p := onePkg("Jötunn", "Mods", "2.0.0", "1.0.0")
	p.Categories = []string{"Γειάς", "Γειάς"}
	p.Versions[0].Description = "100% Ärger"
	p.Versions[0].Downloads = 10
	p.Versions[1].Description = "older description"
	p.Versions[1].Downloads = 4
	ts := seedClient(t, domain.RegistryThunderstoreID, p)
	for _, tc := range []struct {
		name string
		q    domain.PackageSearch
		want []string
	}{
		{"Unicode description", domain.PackageSearch{Query: "  ÄRGER  "}, []string{p.FullName}},
		{"Unicode category fold", domain.PackageSearch{Category: "γειάσ"}, []string{p.FullName}},
		{"literal percent", domain.PackageSearch{Query: "%"}, []string{p.FullName}},
		{"literal underscore", domain.PackageSearch{Query: "_"}, nil},
		{"only latest description", domain.PackageSearch{Query: "older"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ts.Search(t.Context(), tc.q)
			if err != nil {
				t.Fatal(err)
			}
			assertOrder(t, res.Packages, tc.want)
			if res.Total != len(tc.want) {
				t.Fatalf("total = %d, want %d", res.Total, len(tc.want))
			}
			if res.Total > 0 && res.Packages[0].TotalDownloads != 14 {
				t.Fatalf("downloads = %d, want 14", res.Packages[0].TotalDownloads)
			}
		})
	}
	pkg, err := ts.Package(t.Context(), "JÖTUNN", "mods")
	if err != nil || len(pkg.Versions) != 2 || pkg.Versions[1].Version != "1.0.0" {
		t.Fatalf("expected full version history from a case-insensitive lookup; got %+v, %v", pkg, err)
	}
}
