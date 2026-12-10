package mods

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jonasthim/valheim-server-ui/internal/domain"
)

// depPattern splits a Thunderstore/Hexium dependency string
// "Owner-Name-Version" into its parts. Owner (team) names never contain
// hyphens, so owner is the first segment. The version is a dotted numeric
// core with an optional semver prerelease ("-beta.3", which may itself
// contain hyphens) and build ("+build.7") suffix. The name is matched
// lazily, so the split falls at the first hyphen followed by a full
// version: "Owner-Some-Name-1.0.0-rc-1" is name "Some-Name", version
// "1.0.0-rc-1".
var depPattern = regexp.MustCompile(`^([^-]+)-(.+?)-(\d+(?:\.\d+)+(?:-[0-9A-Za-z.-]*[0-9A-Za-z])?(?:\+[0-9A-Za-z.-]+)?)$`)

// parseDependency splits "Owner-Name-Version" as used in a package version's
// dependencies array.
func parseDependency(dep string) (owner, name, version string, err error) {
	m := depPattern.FindStringSubmatch(dep)
	if m == nil {
		return "", "", "", fmt.Errorf("invalid dependency string %q", dep)
	}
	return m[1], m[2], m[3], nil
}

// compareVersions orders two versions with semver precedence
// (ARCHITECTURE.md §12, "Dependency resolution"). The dotted core compares part by part numerically,
// missing parts counting as 0 ("1.2" equals "1.2.0") and non-numeric parts
// by their numeric prefix. On an equal core, a version without a prerelease
// is greater than one with ("2.6.0" > "2.6.0-beta.3"), and two prereleases
// compare identifier by identifier (semver §11). Build metadata ("+...") is
// ignored. Returns <0 if a<b, 0 if equal, >0 if a>b.
func compareVersions(a, b string) int {
	coreA, preA := splitVersion(a)
	coreB, preB := splitVersion(b)
	if c := compareCore(coreA, coreB); c != 0 {
		return c
	}
	switch {
	case preA == "" && preB == "":
		return 0
	case preA == "":
		return 1
	case preB == "":
		return -1
	}
	return comparePrerelease(preA, preB)
}

// splitVersion drops build metadata and splits the rest at the first hyphen
// into the dotted core and the prerelease.
func splitVersion(v string) (core, pre string) {
	if i := strings.IndexByte(v, '+'); i >= 0 {
		v = v[:i]
	}
	if i := strings.IndexByte(v, '-'); i >= 0 {
		return v[:i], v[i+1:]
	}
	return v, ""
}

func compareCore(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := max(len(pa), len(pb))
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va = numericPrefix(pa[i])
		}
		if i < len(pb) {
			vb = numericPrefix(pb[i])
		}
		if va != vb {
			if va < vb {
				return -1
			}
			return 1
		}
	}
	return 0
}

// comparePrerelease compares dot-separated prerelease identifiers: numeric
// ones numerically, numeric below alphanumeric, alphanumeric ones in ASCII
// order; when all shared identifiers are equal the longer list is greater.
func comparePrerelease(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, errA := strconv.Atoi(pa[i])
		nb, errB := strconv.Atoi(pb[i])
		var c int
		switch {
		case errA == nil && errB == nil:
			c = cmp.Compare(na, nb)
		case errA == nil:
			c = -1
		case errB == nil:
			c = 1
		default:
			c = strings.Compare(pa[i], pb[i])
		}
		if c != 0 {
			return c
		}
	}
	return cmp.Compare(len(pa), len(pb))
}

func numericPrefix(s string) int {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	n, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0
	}
	return n
}

// PlanStep is one package to install/upgrade as part of a dependency plan.
type PlanStep struct {
	Owner            string
	Name             string
	Version          string
	Dependencies     []string
	DownloadURL      string
	IconURL          string
	WebsiteURL       string
	AlreadyInstalled bool // satisfied by an existing mod row at >= Version; nothing to do
	Upgrade          bool // an existing mod row is present at a lower version
	FromVersion      string
}

// FullName is the Thunderstore identifier owner-name.
func (s PlanStep) FullName() string { return s.Owner + "-" + s.Name }

// resolvePlan performs a breadth-first walk of dependencies starting at
// owner/name@version (version == "" means latest), skipping the BepInEx pack
// itself (the caller installs it separately when missing) and skipping/
// upgrading already-installed mods per ARCHITECTURE.md §12. installed maps
// "owner-name" (lower-case) to the currently installed domain.Mod.
func resolvePlan(ctx context.Context, ts *Thunderstore, installed map[string]domain.Mod, owner, name, version string) ([]PlanStep, bool, error) {
	type queued struct{ owner, name, version string }

	visited := map[string]bool{}
	var plan []PlanStep
	needsBepInEx := false

	queue := []queued{{owner, name, version}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		key := strings.ToLower(cur.owner + "-" + cur.name)
		if key == strings.ToLower(domain.BepInExOwner+"-"+domain.BepInExName) {
			needsBepInEx = true
			continue
		}
		if visited[key] {
			continue
		}
		visited[key] = true

		pkg, err := ts.Package(ctx, cur.owner, cur.name)
		if err != nil {
			return nil, false, err
		}

		targetVersion := cur.version
		if targetVersion == "" {
			targetVersion = pkg.LatestVersion
		}
		var chosen *domain.PackageVersion
		for i := range pkg.Versions {
			if pkg.Versions[i].Version == targetVersion {
				chosen = &pkg.Versions[i]
				break
			}
		}
		if chosen == nil {
			return nil, false, domain.Ef(domain.CodePackageNotFound, "%s-%s version %s not found", cur.owner, cur.name, targetVersion)
		}

		step := PlanStep{
			Owner:        pkg.Owner,
			Name:         pkg.Name,
			Version:      chosen.Version,
			Dependencies: chosen.Dependencies,
			DownloadURL:  chosen.DownloadURL,
			IconURL:      pkg.IconURL,
			WebsiteURL:   pkg.WebsiteURL,
		}
		if ex, ok := installed[key]; ok {
			if compareVersions(ex.Version, chosen.Version) >= 0 {
				step.AlreadyInstalled = true
			} else {
				step.Upgrade = true
				step.FromVersion = ex.Version
			}
		}
		plan = append(plan, step)

		for _, dep := range chosen.Dependencies {
			dOwner, dName, dVersion, err := parseDependency(dep)
			if err != nil {
				return nil, false, fmt.Errorf("plan %s-%s@%s: %w", cur.owner, cur.name, chosen.Version, err)
			}
			queue = append(queue, queued{dOwner, dName, dVersion})
		}
	}
	return plan, needsBepInEx, nil
}
