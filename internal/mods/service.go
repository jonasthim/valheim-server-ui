package mods

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jonasthim/valheim-server-ui/internal/agent"
	"github.com/jonasthim/valheim-server-ui/internal/domain"
	"github.com/jonasthim/valheim-server-ui/internal/jobs"
)

// InstanceAccessor is the subset of *instance.Service the mods package needs.
// Declared here (rather than depending on the concrete type) so tests can
// substitute a fake and so this package need not import internal/instance
// for anything beyond what it actually calls.
type InstanceAccessor interface {
	Get(ctx context.Context, id string) (*domain.Instance, error)
	Status(ctx context.Context, id string) (*domain.InstanceStatus, error)
	Start(ctx context.Context, id string) (*domain.InstanceStatus, error)
	Stop(ctx context.Context, id string) (*domain.InstanceStatus, error)
	Paths(id string) domain.InstancePaths
	Update(ctx context.Context, id string, name *string, cfg *domain.InstanceConfig, autostart *bool) (*domain.Instance, error)
	MarkPendingRestart(ctx context.Context, id string) error
	PublishStatus(ctx context.Context, id string) error
	Exists(ctx context.Context, id string) (bool, error)
}

// Service satisfies api.ModService and ThunderstoreService satisfies
// api.ThunderstoreService structurally (verified in cmd/valheim-ui/wire_mods.go,
// where they are assigned to deps.Mods / deps.Thunderstore). This package
// deliberately does not import internal/api itself: internal/api's own
// in-package tests import internal/mods (for a real Service in handler
// tests), and this package importing internal/api back would be an import
// cycle for those test files (see internal/jobs/runner.go for the same
// reasoning).

// Service implements api.ModService: BepInEx, installed mods and the config
// editor for one instance.
type Service struct {
	// agent provides the Valheim UI Agent package installed together with
	// BepInEx (nil disables that step).
	agent AgentBundle
	// gameplay provides the opt-in Valheim UI Gameplay package, installed
	// the same way right after the agent (nil disables that step; a missing
	// gameplay bundle at install time is a warning, never a failure of the
	// agent install, see installBepInEx/EnqueueAgentInstall).
	gameplay AgentBundle
	db       *sql.DB
	regs     *Registries
	inst     InstanceAccessor
	runner   *jobs.Runner
	cacheDir string // <data>/cache, for staging uploaded files
	log      *slog.Logger
}

// NewService constructs the mods service over the configured registries.
func NewService(db *sql.DB, regs *Registries, inst InstanceAccessor, runner *jobs.Runner, cacheDir string, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{db: db, regs: regs, inst: inst, runner: runner, cacheDir: cacheDir, log: log}
}

func lowerFullName(owner, name string) string { return strings.ToLower(owner + "-" + name) }

func (s *Service) isRunning(ctx context.Context, instanceID string) (bool, error) {
	st, err := s.inst.Status(ctx, instanceID)
	if err != nil {
		return false, err
	}
	return st.State == domain.StateRunning || st.State == domain.StateStarting, nil
}

// ---------------------------------------------------------------- overview

func (s *Service) Overview(ctx context.Context, instanceID string) (*domain.ModsOverview, error) {
	inst, err := s.inst.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	rows, err := s.listModRows(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	mods := make([]domain.Mod, 0, len(rows))
	for _, r := range rows {
		latest := ""
		if r.Source != domain.ModSourceManual {
			if v, _, ok := s.regs.LatestAcross(ctx, r.Owner, r.Name); ok {
				latest = v
			}
		}
		mods = append(mods, r.toDomain(latest))
	}
	return &domain.ModsOverview{
		BepInEx:        bepinexStatus(ctx, inst.Paths, inst.Config.BepInExEnabled, s.regs.Default()),
		Mods:           mods,
		PendingRestart: inst.Status.PendingRestart,
	}, nil
}

// AgentBundle provides the manager's own server plugin package (see
// internal/agent.Bundle): Fetch returns a local path to valheim-ui-agent.zip.
type AgentBundle interface {
	Fetch(ctx context.Context) (string, error)
	Version() string
}

// SetAgentBundle enables installing the agent plugin with BepInEx.
func (s *Service) SetAgentBundle(b AgentBundle) { s.agent = b }

// SetGameplayBundle enables installing the opt-in Valheim UI Gameplay plugin
// alongside the agent (both with BepInEx, and from EnqueueAgentInstall).
func (s *Service) SetGameplayBundle(b AgentBundle) { s.gameplay = b }

// ---------------------------------------------------------------- bepinex

func (s *Service) installBepInEx(ctx context.Context, log *jobs.Logger, instanceID string) error {
	paths := s.inst.Paths(instanceID)
	reg := s.regs.Default()
	if reg == nil {
		return domain.E(domain.CodePackageNotFound, "no package registry is configured")
	}
	version, ok := reg.LatestVersion(ctx, domain.BepInExOwner, domain.BepInExName)
	if !ok {
		return domain.E(domain.CodePackageNotFound, "bepinex package not found in the thunderstore index")
	}
	log.Printf("installing BepInEx %s", version)
	zipPath, err := reg.Download(ctx, domain.BepInExOwner, domain.BepInExName, version)
	if err != nil {
		return err
	}
	if err := extractBepInExPack(zipPath, paths.Server); err != nil {
		return err
	}
	if err := writePackInfo(paths, packInfo{
		Owner: domain.BepInExOwner, Name: domain.BepInExName, Version: version, InstalledAt: time.Now().UTC(),
	}); err != nil {
		return err
	}
	log.Printf("BepInEx %s installed", version)
	if s.agent != nil {
		// The agent rides along with the loader so every modded server gets
		// the live map, players and admin commands without a second step.
		if err := s.installBundled(ctx, log, instanceID, domain.BundledAgent, s.agent); err != nil {
			log.Printf("warning: %s was not installed: %v (install it later from the Mods tab)", domain.BundledAgent.Title, err)
		}
	}
	if s.gameplay != nil {
		if err := s.installBundled(ctx, log, instanceID, domain.BundledGameplay, s.gameplay); err != nil {
			log.Printf("warning: %s was not installed: %v (install it later from the Mods tab)", domain.BundledGameplay.Title, err)
		} else if err := agent.EnsureGameplayConfig(paths); err != nil {
			log.Printf("warning: %s default config was not written: %v", domain.BundledGameplay.Title, err)
		}
	}
	return nil
}

// installBundled fetches plugin p's package from bundle b and installs it as
// a managed mod (source "bundled"), replacing any previous version's files.
func (s *Service) installBundled(ctx context.Context, log *jobs.Logger, instanceID string, p domain.BundledPlugin, b AgentBundle) error {
	paths := s.inst.Paths(instanceID)
	zipPath, err := b.Fetch(ctx)
	if err != nil {
		return err
	}
	_, _, version, deps, err := manualZipIdentity(zipPath)
	if err != nil {
		return err
	}
	owner, name := p.Owner, p.Name
	existing, err := s.getModByFullName(ctx, instanceID, owner, name)
	if err != nil {
		return err
	}
	log.Printf("installing %s %s", p.Title, version)
	files, err := extractPackage(zipPath, paths.Server, owner, name)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if existing != nil {
		if stale := filesToRemove(existing.Files, files); len(stale) > 0 {
			if err := removeManagedFiles(paths.Server, stale); err != nil {
				return err
			}
		}
		if !existing.Enabled {
			if files, err = setFilesEnabled(paths.Server, files, false); err != nil {
				return err
			}
		}
		row := *existing
		row.Source = domain.ModSourceBundled
		row.Version = version
		row.Files = files
		row.Deps = deps
		row.UpdatedAt = &now
		if err := s.saveModRow(ctx, row); err != nil {
			return err
		}
	} else {
		row := modRow{
			InstanceID: instanceID, Source: domain.ModSourceBundled,
			Owner: owner, Name: name, Version: version, Enabled: true,
			Files: files, Deps: deps, InstalledAt: now,
		}
		if _, err := s.insertModRow(ctx, row); err != nil {
			return err
		}
	}
	log.Printf("%s %s installed", p.Title, version)
	return nil
}

// EnqueueAgentInstall installs or updates the agent plugin on its own (for
// instances that had BepInEx before the agent existed, or after a manager
// upgrade shipped a newer plugin). The instance must be stopped: the game
// keeps plugin assemblies open while it runs.
func (s *Service) EnqueueAgentInstall(ctx context.Context, instanceID string, stopIfRunning bool, requestedBy string) (*domain.Job, error) {
	if s.agent == nil {
		return nil, domain.E(domain.CodeConflict, "no agent package is available in this build")
	}
	inst, err := s.inst.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	if !bepinexInstalled(inst.Paths) {
		return nil, domain.E(domain.CodeBepInExMissing, "bepinex is not installed")
	}
	running := inst.Status.State == domain.StateRunning || inst.Status.State == domain.StateStarting
	if running && !stopIfRunning {
		return nil, domain.Ef(domain.CodeInstanceRunning, "instance %q must be stopped first, or pass stop_if_running", instanceID)
	}
	return s.runner.Enqueue(ctx, jobs.Spec{
		Type: domain.JobAgentInstall, InstanceID: instanceID, Title: "Install/update Valheim UI plugins",
		RequestedBy: requestedBy, Exclusive: true,
	}, func(ctx context.Context, log *jobs.Logger) error {
		err := withStoppedInstance(ctx, s.inst, instanceID, log, func(ctx context.Context) error {
			// The agent is the one this job is named for: its failure fails
			// the job. The gameplay plugin rides along, same as it does with
			// BepInEx install, but a problem with it is only a warning.
			if err := s.installBundled(ctx, log, instanceID, domain.BundledAgent, s.agent); err != nil {
				return err
			}
			if s.gameplay != nil {
				if err := s.installBundled(ctx, log, instanceID, domain.BundledGameplay, s.gameplay); err != nil {
					log.Printf("warning: %s was not installed: %v (install it later from the Mods tab)", domain.BundledGameplay.Title, err)
				} else if err := agent.EnsureGameplayConfig(s.inst.Paths(instanceID)); err != nil {
					log.Printf("warning: %s default config was not written: %v", domain.BundledGameplay.Title, err)
				}
			}
			return nil
		})
		if err == nil {
			err = s.finishModJob(ctx, instanceID)
		}
		if pubErr := s.inst.PublishStatus(ctx, instanceID); pubErr != nil {
			s.log.Warn("publish status after agent install", "instance", instanceID, "err", pubErr)
		}
		return err
	})
}

func (s *Service) EnqueueBepInExInstall(ctx context.Context, instanceID string, stopIfRunning bool, requestedBy string) (*domain.Job, error) {
	inst, err := s.inst.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	running := inst.Status.State == domain.StateRunning || inst.Status.State == domain.StateStarting
	if running && !stopIfRunning {
		return nil, domain.Ef(domain.CodeInstanceRunning, "instance %q must be stopped first, or pass stop_if_running", instanceID)
	}

	return s.runner.Enqueue(ctx, jobs.Spec{
		Type: domain.JobBepInExInstall, InstanceID: instanceID, Title: "Install/upgrade BepInEx",
		RequestedBy: requestedBy, Exclusive: true,
	}, func(ctx context.Context, log *jobs.Logger) error {
		err := withStoppedInstance(ctx, s.inst, instanceID, log, func(ctx context.Context) error {
			return s.installBepInEx(ctx, log, instanceID)
		})
		if pubErr := s.inst.PublishStatus(ctx, instanceID); pubErr != nil {
			s.log.Warn("publish status after bepinex install", "instance", instanceID, "err", pubErr)
		}
		return err
	})
}

func (s *Service) SetBepInExEnabled(ctx context.Context, instanceID string, enabled bool) (*domain.ModsOverview, error) {
	inst, err := s.inst.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	if enabled && !bepinexInstalled(inst.Paths) {
		return nil, domain.E(domain.CodeBepInExMissing, "bepinex is not installed")
	}
	cfg := inst.Config
	cfg.BepInExEnabled = enabled
	if _, err := s.inst.Update(ctx, instanceID, nil, &cfg, nil); err != nil {
		return nil, err
	}
	return s.Overview(ctx, instanceID)
}

// ---------------------------------------------------------------- install / resolver

func (s *Service) installedIndex(ctx context.Context, instanceID string, excludeID int64) (map[string]domain.Mod, error) {
	rows, err := s.listModRows(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]domain.Mod, len(rows))
	for _, r := range rows {
		if r.ID == excludeID {
			continue
		}
		out[r.fullNameLower()] = r.toDomain("")
	}
	return out, nil
}

func logPlan(log *jobs.Logger, needsBepInEx, bepinexAlready bool, plan []PlanStep) {
	log.Printf("dependency plan:")
	if needsBepInEx && !bepinexAlready {
		log.Printf("  - install BepInEx (missing)")
	}
	for _, st := range plan {
		switch {
		case st.AlreadyInstalled:
			log.Printf("  - %s-%s@%s (already installed, skipping)", st.Owner, st.Name, st.Version)
		case st.Upgrade:
			log.Printf("  - %s-%s: upgrade %s -> %s", st.Owner, st.Name, st.FromVersion, st.Version)
		default:
			log.Printf("  - %s-%s@%s (new install)", st.Owner, st.Name, st.Version)
		}
	}
}

// installStep downloads (from reg) and extracts one plan step, inserting or
// updating its mods row with the given source registry. force makes it
// (re)install even when st.AlreadyInstalled (used by an explicit "update to
// this version" request).
func (s *Service) installStep(ctx context.Context, log *jobs.Logger, instanceID string, reg *Thunderstore, source domain.ModSource, st PlanStep, force bool) error {
	if st.AlreadyInstalled && !force {
		return nil
	}
	paths := s.inst.Paths(instanceID)

	existing, err := s.getModByFullName(ctx, instanceID, st.Owner, st.Name)
	if err != nil {
		return err
	}
	if existing != nil && (st.Upgrade || force) {
		if err := removeManagedFiles(paths.Server, existing.Files); err != nil {
			return fmt.Errorf("remove previous version files: %w", err)
		}
	}

	log.Printf("downloading %s-%s@%s", st.Owner, st.Name, st.Version)
	zipPath, err := reg.Download(ctx, st.Owner, st.Name, st.Version)
	if err != nil {
		return err
	}
	files, err := extractPackage(zipPath, paths.Server, st.Owner, st.Name)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	if existing != nil {
		if !existing.Enabled {
			if files, err = setFilesEnabled(paths.Server, files, false); err != nil {
				return err
			}
		}
		row := *existing
		row.Source = source
		row.Version = st.Version
		row.Files = files
		row.Deps = st.Dependencies
		row.WebsiteURL = st.WebsiteURL
		row.IconURL = st.IconURL
		row.UpdatedAt = &now
		return s.saveModRow(ctx, row)
	}

	row := modRow{
		InstanceID: instanceID, Source: source,
		Owner: st.Owner, Name: st.Name, Version: st.Version, Enabled: true,
		Files: files, Deps: st.Dependencies, WebsiteURL: st.WebsiteURL, IconURL: st.IconURL,
		InstalledAt: now,
	}
	_, err = s.insertModRow(ctx, row)
	return err
}

func (s *Service) finishModJob(ctx context.Context, instanceID string) error {
	running, err := s.isRunning(ctx, instanceID)
	if err != nil {
		return err
	}
	if running {
		if err := s.inst.MarkPendingRestart(ctx, instanceID); err != nil {
			return err
		}
	}
	return s.inst.PublishStatus(ctx, instanceID)
}

func (s *Service) runInstall(ctx context.Context, log *jobs.Logger, instanceID, registry, owner, name, version string) error {
	paths := s.inst.Paths(instanceID)
	reg := s.regs.GetOrDefault(registry)
	if reg == nil {
		return domain.E(domain.CodePackageNotFound, "no package registry is configured")
	}
	source := domain.ModSource(reg.ID())
	installed, err := s.installedIndex(ctx, instanceID, 0)
	if err != nil {
		return err
	}
	plan, needsBepInEx, err := resolvePlan(ctx, reg, installed, owner, name, version)
	if err != nil {
		return err
	}
	logPlan(log, needsBepInEx, bepinexInstalled(paths), plan)

	if needsBepInEx && !bepinexInstalled(paths) {
		if err := s.installBepInEx(ctx, log, instanceID); err != nil {
			return fmt.Errorf("install bepinex: %w", err)
		}
	}
	for _, st := range plan {
		if err := s.installStep(ctx, log, instanceID, reg, source, st, false); err != nil {
			return err
		}
	}
	log.SetSummary("plan", planSummary(plan))
	return s.finishModJob(ctx, instanceID)
}

func planSummary(plan []PlanStep) []string {
	out := make([]string, len(plan))
	for i, st := range plan {
		out[i] = st.FullName() + "@" + st.Version
	}
	return out
}

func (s *Service) EnqueueInstall(ctx context.Context, instanceID, registry, owner, name, version, requestedBy string) (*domain.Job, error) {
	if _, err := s.inst.Get(ctx, instanceID); err != nil {
		return nil, err
	}
	if err := validateSlug(owner); err != nil {
		return nil, err
	}
	if err := validateSlug(name); err != nil {
		return nil, err
	}
	if registry != "" {
		if _, ok := s.regs.Lookup(registry); !ok {
			return nil, domain.Validation([]domain.FieldError{{Field: "registry", Message: fmt.Sprintf("unknown registry %q", registry)}})
		}
	}
	reg := s.regs.GetOrDefault(registry)
	if reg == nil {
		return nil, domain.E(domain.CodePackageNotFound, "no package registry is configured")
	}
	if _, err := reg.Package(ctx, owner, name); err != nil {
		return nil, err
	}

	title := fmt.Sprintf("Install %s-%s", owner, name)
	return s.runner.Enqueue(ctx, jobs.Spec{Type: domain.JobModInstall, InstanceID: instanceID, Title: title, RequestedBy: requestedBy},
		func(ctx context.Context, log *jobs.Logger) error {
			return s.runInstall(ctx, log, instanceID, reg.ID(), owner, name, version)
		})
}

// ---------------------------------------------------------------- upload

func (s *Service) EnqueueUpload(ctx context.Context, instanceID, filename string, r io.Reader, requestedBy string) (*domain.Job, error) {
	if _, err := s.inst.Get(ctx, instanceID); err != nil {
		return nil, err
	}
	lower := strings.ToLower(filename)
	isZip := strings.HasSuffix(lower, ".zip")
	isDLL := strings.HasSuffix(lower, ".dll")
	if !isZip && !isDLL {
		return nil, domain.E(domain.CodeValidationFailed, "upload must be a .zip or .dll file")
	}

	tmpDir := filepath.Join(s.cacheDir, "mods-uploads")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return nil, fmt.Errorf("create upload temp dir: %w", err)
	}
	tmp, err := os.CreateTemp(tmpDir, "upload-*.bin")
	if err != nil {
		return nil, fmt.Errorf("create temp upload file: %w", err)
	}
	tmpPath := tmp.Name()
	_, copyErr := io.Copy(tmp, r)
	closeErr := tmp.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return nil, domain.Wrap(domain.CodeValidationFailed, "read uploaded file", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("close temp upload file: %w", closeErr)
	}
	if isZip {
		if err := verifyZip(tmpPath); err != nil {
			_ = os.Remove(tmpPath)
			return nil, domain.Wrap(domain.CodeValidationFailed, "uploaded file is not a valid zip", err)
		}
	}

	title := "Install uploaded mod " + filename
	return s.runner.Enqueue(ctx, jobs.Spec{Type: domain.JobModInstall, InstanceID: instanceID, Title: title, RequestedBy: requestedBy},
		func(ctx context.Context, log *jobs.Logger) error {
			defer func() { _ = os.Remove(tmpPath) }()
			return s.runUpload(ctx, log, instanceID, tmpPath, filename, isZip)
		})
}

// filesToRemove returns the entries of oldFiles not present in newFiles.
func filesToRemove(oldFiles, newFiles []string) []string {
	newSet := make(map[string]bool, len(newFiles))
	for _, f := range newFiles {
		newSet[f] = true
	}
	var out []string
	for _, f := range oldFiles {
		if !newSet[f] {
			out = append(out, f)
		}
	}
	return out
}

func (s *Service) runUpload(ctx context.Context, log *jobs.Logger, instanceID, tmpPath, filename string, isZip bool) error {
	paths := s.inst.Paths(instanceID)

	var owner, name, version string
	var deps []string
	if isZip {
		var err error
		owner, name, version, deps, err = manualZipIdentity(tmpPath)
		if err != nil {
			return err
		}
	} else {
		owner = "local"
		name = sanitizeSlug(strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename)))
		version = "0.0.0"
	}
	if err := validateSlug(owner); err != nil {
		return err
	}
	if err := validateSlug(name); err != nil {
		return err
	}

	existing, err := s.getModByFullName(ctx, instanceID, owner, name)
	if err != nil {
		return err
	}

	var files []string
	if isZip {
		log.Printf("installing uploaded package %s as %s-%s@%s", filename, owner, name, version)
		files, err = extractPackage(tmpPath, paths.Server, owner, name)
	} else {
		log.Printf("installing uploaded dll %s as %s-%s", filename, owner, name)
		_, _, files, err = installSingleDLL(tmpPath, paths.Server, filename)
	}
	if err != nil {
		return err
	}

	if existing != nil {
		if stale := filesToRemove(existing.Files, files); len(stale) > 0 {
			if err := removeManagedFiles(paths.Server, stale); err != nil {
				return err
			}
		}
	}

	now := time.Now().UTC()
	if existing != nil {
		if !existing.Enabled {
			if files, err = setFilesEnabled(paths.Server, files, false); err != nil {
				return err
			}
		}
		row := *existing
		row.Version = version
		row.Files = files
		row.Deps = deps
		row.UpdatedAt = &now
		if err := s.saveModRow(ctx, row); err != nil {
			return err
		}
	} else {
		row := modRow{
			InstanceID: instanceID, Source: domain.ModSourceManual,
			Owner: owner, Name: name, Version: version, Enabled: true,
			Files: files, Deps: deps, InstalledAt: now,
		}
		if _, err := s.insertModRow(ctx, row); err != nil {
			return err
		}
	}
	log.Printf("installed %s-%s@%s", owner, name, version)
	return s.finishModJob(ctx, instanceID)
}

// ---------------------------------------------------------------- enable/disable/uninstall/update

func (s *Service) SetEnabled(ctx context.Context, instanceID string, modID int64, enabled bool) (*domain.Mod, error) {
	row, err := s.getModRow(ctx, instanceID, modID)
	if err != nil {
		return nil, err
	}
	paths := s.inst.Paths(instanceID)

	if row.Enabled != enabled {
		files, err := setFilesEnabled(paths.Server, row.Files, enabled)
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		row.Files = files
		row.Enabled = enabled
		row.UpdatedAt = &now
		if err := s.saveModRow(ctx, row); err != nil {
			return nil, err
		}
		if err := s.finishModJob(ctx, instanceID); err != nil {
			return nil, err
		}
	}

	latest := ""
	if row.Source != domain.ModSourceManual {
		if v, _, ok := s.regs.LatestAcross(ctx, row.Owner, row.Name); ok {
			latest = v
		}
	}
	m := row.toDomain(latest)
	return &m, nil
}

func (s *Service) EnqueueUninstall(ctx context.Context, instanceID string, modID int64, removeConfigs []string, requestedBy string) (*domain.Job, error) {
	row, err := s.getModRow(ctx, instanceID, modID)
	if err != nil {
		return nil, err
	}
	// Validate the config names up front so a bad request fails synchronously.
	for _, name := range removeConfigs {
		if err := configFileName(name); err != nil {
			return nil, err
		}
	}
	title := fmt.Sprintf("Uninstall %s-%s", row.Owner, row.Name)
	return s.runner.Enqueue(ctx, jobs.Spec{Type: domain.JobModUninstall, InstanceID: instanceID, Title: title, RequestedBy: requestedBy},
		func(ctx context.Context, log *jobs.Logger) error {
			paths := s.inst.Paths(instanceID)
			log.Printf("removing %s-%s@%s", row.Owner, row.Name, row.Version)
			if err := removeManagedFiles(paths.Server, row.Files); err != nil {
				return err
			}
			if err := s.deleteModRow(ctx, instanceID, modID); err != nil {
				return err
			}
			if len(removeConfigs) > 0 {
				log.Printf("removing %d config file(s): %s", len(removeConfigs), strings.Join(removeConfigs, ", "))
				if err := removeConfigFiles(paths, removeConfigs); err != nil {
					return err
				}
			}
			return s.finishModJob(ctx, instanceID)
		})
}

func (s *Service) runUpdate(ctx context.Context, log *jobs.Logger, instanceID string, row modRow, version string) error {
	if row.Source == domain.ModSourceManual {
		return domain.E(domain.CodeValidationFailed, "cannot update a manually-uploaded mod")
	}
	// Latest wins across registries: an explicit version comes from whichever
	// registry has it; "latest" is the newest across both, and the mod's
	// source switches to wherever the update was pulled from.
	var reg *Thunderstore
	target := version
	if version != "" {
		r, ok := s.regs.FindVersion(ctx, row.Owner, row.Name, version)
		if !ok {
			return domain.Ef(domain.CodePackageNotFound, "%s-%s version %s not found in any registry", row.Owner, row.Name, version)
		}
		reg = r
	} else {
		v, r, ok := s.regs.LatestAcross(ctx, row.Owner, row.Name)
		if !ok {
			return domain.Ef(domain.CodePackageNotFound, "%s-%s not found in any registry", row.Owner, row.Name)
		}
		reg, target = r, v
	}
	source := domain.ModSource(reg.ID())
	installed, err := s.installedIndex(ctx, instanceID, row.ID)
	if err != nil {
		return err
	}
	plan, needsBepInEx, err := resolvePlan(ctx, reg, installed, row.Owner, row.Name, target)
	if err != nil {
		return err
	}
	paths := s.inst.Paths(instanceID)
	logPlan(log, needsBepInEx, bepinexInstalled(paths), plan)

	if needsBepInEx && !bepinexInstalled(paths) {
		if err := s.installBepInEx(ctx, log, instanceID); err != nil {
			return fmt.Errorf("install bepinex: %w", err)
		}
	}
	for _, st := range plan {
		force := strings.EqualFold(st.Owner, row.Owner) && strings.EqualFold(st.Name, row.Name)
		if err := s.installStep(ctx, log, instanceID, reg, source, st, force); err != nil {
			return err
		}
	}
	log.SetSummary("plan", planSummary(plan))
	return s.finishModJob(ctx, instanceID)
}

func (s *Service) EnqueueUpdate(ctx context.Context, instanceID string, modID int64, version, requestedBy string) (*domain.Job, error) {
	row, err := s.getModRow(ctx, instanceID, modID)
	if err != nil {
		return nil, err
	}
	if row.Source == domain.ModSourceManual {
		return nil, domain.E(domain.CodeValidationFailed, "cannot update a manually-uploaded mod")
	}
	title := fmt.Sprintf("Update %s-%s", row.Owner, row.Name)
	return s.runner.Enqueue(ctx, jobs.Spec{Type: domain.JobModUpdate, InstanceID: instanceID, Title: title, RequestedBy: requestedBy},
		func(ctx context.Context, log *jobs.Logger) error {
			return s.runUpdate(ctx, log, instanceID, row, version)
		})
}

// ---------------------------------------------------------------- config editor

func (s *Service) ListConfigs(ctx context.Context, instanceID string) ([]domain.ConfigFileInfo, error) {
	inst, err := s.inst.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	return listConfigFiles(inst.Paths)
}

func (s *Service) GetConfig(ctx context.Context, instanceID, file string) (*domain.ConfigFile, error) {
	inst, err := s.inst.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	return readConfigFile(inst.Paths, file)
}

func (s *Service) UpdateConfig(ctx context.Context, instanceID, file string, upd domain.ConfigFileUpdate) (*domain.ConfigFile, error) {
	inst, err := s.inst.Get(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	cf, err := writeConfigFile(inst.Paths, file, upd)
	if err != nil {
		return nil, err
	}
	if err := s.finishModJob(ctx, instanceID); err != nil {
		return nil, err
	}
	return cf, nil
}

// ---------------------------------------------------------------- export

// ExportProfile builds an r2modman/Gale client profile (BuildR2Profile) from
// the mods and BepInEx config files currently installed on instanceID: the
// mods the same way Overview reports them, and the config files the same way
// ListConfigs+GetConfig obtain them (list, then read each).
func (s *Service) ExportProfile(ctx context.Context, instanceID string) ([]byte, []string, error) {
	overview, err := s.Overview(ctx, instanceID)
	if err != nil {
		return nil, nil, fmt.Errorf("load mods: %w", err)
	}
	inst, err := s.inst.Get(ctx, instanceID)
	if err != nil {
		return nil, nil, fmt.Errorf("load instance: %w", err)
	}
	infos, err := listConfigFiles(inst.Paths)
	if err != nil {
		return nil, nil, fmt.Errorf("list config files: %w", err)
	}
	configs := make([]domain.ConfigFile, 0, len(infos))
	for _, info := range infos {
		cf, err := readConfigFile(inst.Paths, info.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("read config file %s: %w", info.Name, err)
		}
		configs = append(configs, *cf)
	}
	zipBytes, skipped, err := BuildR2Profile(instanceID, overview.Mods, configs)
	if err != nil {
		return nil, nil, fmt.Errorf("build r2 profile: %w", err)
	}
	return zipBytes, skipped, nil
}

// ---------------------------------------------------------------- thunderstore

// ThunderstoreService implements api.ThunderstoreService over the configured
// registries, adding the job-queued index refresh. Browse operations route to
// one registry by id (empty/unknown → the default registry); refresh updates
// every registry.
type ThunderstoreService struct {
	regs   *Registries
	runner *jobs.Runner
}

// NewThunderstoreService constructs the service.
func NewThunderstoreService(regs *Registries, runner *jobs.Runner) *ThunderstoreService {
	return &ThunderstoreService{regs: regs, runner: runner}
}

func (s *ThunderstoreService) Registries() []domain.Registry { return s.regs.List() }

func (s *ThunderstoreService) Search(ctx context.Context, registry string, q domain.PackageSearch) (*domain.PackageSearchResult, error) {
	reg := s.regs.GetOrDefault(registry)
	if reg == nil {
		return nil, domain.E(domain.CodePackageNotFound, "no package registry is configured")
	}
	return reg.Search(ctx, q)
}

func (s *ThunderstoreService) Package(ctx context.Context, registry, owner, name string) (*domain.Package, error) {
	reg := s.regs.GetOrDefault(registry)
	if reg == nil {
		return nil, domain.E(domain.CodePackageNotFound, "no package registry is configured")
	}
	return reg.Package(ctx, owner, name)
}

func (s *ThunderstoreService) Categories(ctx context.Context, registry string) ([]string, error) {
	reg := s.regs.GetOrDefault(registry)
	if reg == nil {
		return []string{}, nil
	}
	return reg.Categories(ctx)
}

func (s *ThunderstoreService) EnqueueRefresh(ctx context.Context, requestedBy string) (*domain.Job, error) {
	return s.runner.Enqueue(ctx, jobs.Spec{
		Type: domain.JobThunderstoreRefresh, InstanceID: "", Title: "Refresh mod registries",
		RequestedBy: requestedBy, Exclusive: true,
	}, func(ctx context.Context, log *jobs.Logger) error {
		log.Printf("refreshing mod registries")
		if err := s.regs.RefreshAll(ctx); err != nil {
			return err
		}
		if def := s.regs.Default(); def != nil {
			updatedAt := def.IndexUpdatedAt()
			log.Printf("registries refreshed (updated_at=%s)", updatedAt.Format(time.RFC3339))
			log.SetSummary("updated_at", updatedAt)
		}
		return nil
	})
}
