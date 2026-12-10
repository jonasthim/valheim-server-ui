package mods

import (
	"context"
	"testing"
	"time"

	"github.com/jonasthim/valheim-server-ui/internal/domain"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0.1", "1.0.0", 1},
		{"1.0.0", "1.0.1", -1},
		{"2.0.0", "1.9.9", 1},
		{"1.2", "1.2.0", 0},
		{"1.10.0", "1.9.0", 1},
		// Prerelease precedence (semver §11): a prerelease sorts below its
		// release, identifiers compare numerically when numeric, numeric
		// identifiers sort below alphanumeric ones, and more identifiers win
		// when the shared ones are equal. Build metadata is ignored.
		{"2.6.0-beta.3", "2.6.0", -1},
		{"2.6.0", "2.6.0-beta.3", 1},
		{"2.6.0-beta.3", "2.6.0-beta.3", 0},
		{"2.6.0-beta.10", "2.6.0-beta.9", 1},
		{"2.6.0-beta.3", "2.6.0-alpha.9", 1},
		{"2.6.0-rc.1", "2.6.0-beta.11", 1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-1", "1.0.0-alpha", -1},
		{"2.6.0-beta.3", "2.5.9", 1},
		{"1.0.0+build.5", "1.0.0", 0},
		{"1.0.0-rc.1+build.5", "1.0.0-rc.1", 0},
	}
	for _, c := range cases {
		if got := compareVersions(c.a, c.b); sign(got) != sign(c.want) {
			t.Errorf("compareVersions(%q,%q) = %d, want sign %d", c.a, c.b, got, c.want)
		}
	}
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	default:
		return 0
	}
}

func TestParseDependency(t *testing.T) {
	owner, name, version, err := parseDependency("denikson-BepInExPack_Valheim-5.4.2202")
	if err != nil {
		t.Fatalf("parseDependency: %v", err)
	}
	if owner != "denikson" || name != "BepInExPack_Valheim" || version != "5.4.2202" {
		t.Errorf("got %q %q %q", owner, name, version)
	}

	owner, name, version, err = parseDependency("Alice-CoreLib-1.0.0")
	if err != nil {
		t.Fatalf("parseDependency: %v", err)
	}
	if owner != "Alice" || name != "CoreLib" || version != "1.0.0" {
		t.Errorf("got %q %q %q", owner, name, version)
	}

	if _, _, _, err := parseDependency("not-a-valid-dependency"); err == nil {
		t.Error("expected an error for a dependency string with no version suffix")
	}
}

func TestParseDependency_Versions(t *testing.T) {
	cases := []struct {
		dep                  string
		owner, name, version string
	}{
		// Issue #9: prerelease versions from Thunderstore and Hexium.
		{"ArgusMagnus-ServersideQoL-2.6.0-beta.3", "ArgusMagnus", "ServersideQoL", "2.6.0-beta.3"},
		{"ArgusMagnus-ServersideQoL_AutoPortalHub-2.6.0-beta.3", "ArgusMagnus", "ServersideQoL_AutoPortalHub", "2.6.0-beta.3"},
		{"Alice-Lib-1.0.0-rc-1", "Alice", "Lib", "1.0.0-rc-1"},
		{"Alice-Lib-1.0.0+build.7", "Alice", "Lib", "1.0.0+build.7"},
		{"Alice-Lib-1.0.0-rc.1+build.7", "Alice", "Lib", "1.0.0-rc.1+build.7"},
		// Hyphenated package names still split at the version.
		{"Alice-Some-Name-1.0.0", "Alice", "Some-Name", "1.0.0"},
		{"Alice-Some-Name-1.0.0-beta.2", "Alice", "Some-Name", "1.0.0-beta.2"},
		// A digit-led name segment is not mistaken for the version.
		{"Alice-Name2-3-1.0.0", "Alice", "Name2-3", "1.0.0"},
	}
	for _, c := range cases {
		owner, name, version, err := parseDependency(c.dep)
		if err != nil {
			t.Errorf("parseDependency(%q): %v", c.dep, err)
			continue
		}
		if owner != c.owner || name != c.name || version != c.version {
			t.Errorf("parseDependency(%q) = %q %q %q, want %q %q %q", c.dep, owner, name, version, c.owner, c.name, c.version)
		}
	}

	for _, bad := range []string{"", "Alice-1.0.0", "Alice-Lib-", "Alice-Lib-beta", "Alice-Lib-1.0.0-", "-Lib-1.0.0"} {
		if _, _, _, err := parseDependency(bad); err == nil {
			t.Errorf("parseDependency(%q): expected an error", bad)
		}
	}
}

func TestResolvePlan_TwoDependencies(t *testing.T) {
	ts, _ := newMiniThunderstore(t)

	plan, needsBepInEx, err := resolvePlan(context.Background(), ts, nil, "Alice", "Awesome", "")
	if err != nil {
		t.Fatalf("resolvePlan: %v", err)
	}
	if !needsBepInEx {
		t.Error("expected the plan to require BepInEx (a transitive dependency)")
	}

	byName := map[string]PlanStep{}
	for _, st := range plan {
		byName[st.FullName()] = st
	}
	if len(plan) != 2 {
		t.Fatalf("expected 2 steps (Awesome + CoreLib), got %d: %+v", len(plan), plan)
	}
	if _, ok := byName["Alice-Awesome"]; !ok {
		t.Error("expected Awesome in the plan")
	}
	core, ok := byName["Alice-CoreLib"]
	if !ok {
		t.Fatal("expected CoreLib in the plan (Awesome's dependency)")
	}
	if core.Version != "1.0.0" {
		t.Errorf("expected CoreLib@1.0.0, got %q", core.Version)
	}
	if core.AlreadyInstalled || core.Upgrade {
		t.Errorf("expected a fresh install for CoreLib, got %+v", core)
	}
}

func TestResolvePlan_SkipsAlreadyInstalled(t *testing.T) {
	ts, _ := newMiniThunderstore(t)
	installed := map[string]domain.Mod{
		"alice-corelib": {Owner: "Alice", Name: "CoreLib", Version: "1.0.0"},
	}
	plan, _, err := resolvePlan(context.Background(), ts, installed, "Alice", "Awesome", "")
	if err != nil {
		t.Fatalf("resolvePlan: %v", err)
	}
	for _, st := range plan {
		if st.FullName() == "Alice-CoreLib" && !st.AlreadyInstalled {
			t.Errorf("expected CoreLib at the required version to be marked already installed: %+v", st)
		}
	}
}

func TestResolvePlan_UpgradesLowerVersion(t *testing.T) {
	ts, _ := newMiniThunderstore(t)
	installed := map[string]domain.Mod{
		"alice-corelib": {Owner: "Alice", Name: "CoreLib", Version: "0.5.0"},
	}
	plan, _, err := resolvePlan(context.Background(), ts, installed, "Alice", "Awesome", "")
	if err != nil {
		t.Fatalf("resolvePlan: %v", err)
	}
	found := false
	for _, st := range plan {
		if st.FullName() == "Alice-CoreLib" {
			found = true
			if !st.Upgrade || st.FromVersion != "0.5.0" || st.Version != "1.0.0" {
				t.Errorf("expected an upgrade from 0.5.0 to 1.0.0, got %+v", st)
			}
		}
	}
	if !found {
		t.Fatal("expected CoreLib in the plan")
	}
}

func TestResolvePlan_UnknownPackage(t *testing.T) {
	ts, _ := newMiniThunderstore(t)
	if _, _, err := resolvePlan(context.Background(), ts, nil, "Nobody", "Nothing", ""); err == nil {
		t.Fatal("expected an error resolving an unknown package")
	} else if de := domain.AsError(err); de.Code != domain.CodePackageNotFound {
		t.Errorf("expected package_not_found, got %v", de.Code)
	}
}

// TestResolvePlan_PrereleaseDependency reproduces issue #9: a package whose
// dependency pins a prerelease ("…-2.6.0-beta.3") plans instead of failing,
// and an installed release of that dependency is upgraded to the prerelease.
func TestResolvePlan_PrereleaseDependency(t *testing.T) {
	now := time.Now().UTC()
	pkg := func(name, version string, deps ...string) rawPackage {
		return rawPackage{
			Name: name, FullName: "ArgusMagnus-" + name, Owner: "ArgusMagnus",
			DateCreated: now, DateUpdated: now,
			Versions: []rawVersion{{
				Name: name, FullName: "ArgusMagnus-" + name + "-" + version, VersionNumber: version,
				DateCreated: now, Dependencies: deps,
				DownloadURL: "https://thunderstore.io/package/download/ArgusMagnus/" + name + "/" + version + "/",
			}},
		}
	}
	srv := newTestThunderstoreServer(t, []rawPackage{
		pkg("ServersideQoL", "2.6.0-beta.3"),
		pkg("ServersideQoL_AutoPortalHub", "2.6.0-beta.3", "ArgusMagnus-ServersideQoL-2.6.0-beta.3"),
	})
	ts := newThunderstoreClient(srv.client(), t.TempDir(), func() time.Duration { return time.Hour }, "test-agent", nil)
	if err := ts.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	cases := []struct {
		name          string
		installedCore string
		wantUpgrade   bool
		wantInstalled bool
	}{
		{"fresh install", "", false, false},
		{"upgrade from release", "2.5.0", true, false},
		{"prerelease already installed", "2.6.0-beta.3", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			installed := map[string]domain.Mod{}
			if c.installedCore != "" {
				installed["argusmagnus-serversideqol"] = domain.Mod{Owner: "ArgusMagnus", Name: "ServersideQoL", Version: c.installedCore}
			}
			plan, _, err := resolvePlan(context.Background(), ts, installed, "ArgusMagnus", "ServersideQoL_AutoPortalHub", "2.6.0-beta.3")
			if err != nil {
				t.Fatalf("resolvePlan: %v", err)
			}
			if len(plan) != 2 {
				t.Fatalf("expected 2 steps, got %+v", plan)
			}
			core := plan[1]
			if core.FullName() != "ArgusMagnus-ServersideQoL" || core.Version != "2.6.0-beta.3" {
				t.Fatalf("expected ServersideQoL@2.6.0-beta.3, got %+v", core)
			}
			if core.Upgrade != c.wantUpgrade || core.AlreadyInstalled != c.wantInstalled {
				t.Errorf("upgrade=%v alreadyInstalled=%v, want %v/%v", core.Upgrade, core.AlreadyInstalled, c.wantUpgrade, c.wantInstalled)
			}
		})
	}
}
