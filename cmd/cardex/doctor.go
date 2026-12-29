package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/homeguard"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/positioning"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

const doctorUsagePurpose = "inspect the home, database, tools, channel config, and storage volumes"

type finding struct {
	problem    string
	suggestion string
}

type channelHealthDiagnostic struct {
	Health          model.Health `json:"health,omitempty"`
	ScopedModels    []string     `json:"scoped_models,omitempty"`
	RecoveryCommand string       `json:"recovery_command,omitempty"`
}

func healthDiagnostic(ch model.Channel) channelHealthDiagnostic {
	if ch.Health != model.HealthDegraded && ch.Health != model.HealthAuthFailed {
		return channelHealthDiagnostic{}
	}
	scope, names, diagnostic := model.SplitHealthScope(ch.LastError)
	if ch.Health == model.HealthDegraded && scope == "" {
		names = model.UnavailableModels(diagnostic)
	}
	return channelHealthDiagnostic{
		Health: ch.Health, ScopedModels: names,
		RecoveryCommand: "cardex channel set -id " + ch.ID + " -health ok",
	}
}

func (h channelHealthDiagnostic) description() string {
	text := "health=" + string(h.Health)
	if h.Health == model.HealthAuthFailed || len(h.ScopedModels) == 0 {
		text += " scope=channel"
	}
	if len(h.ScopedModels) != 0 {
		text += " scoped_models=" + strings.Join(h.ScopedModels, ",")
	}
	return text
}

func cmdDoctor(home string, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("doctor", doctorUsagePurpose, "no command arguments", stdout, stderr)
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	lines, items := collectDoctor(home)
	for _, line := range lines {
		fmt.Fprintln(stdout, line)
	}
	for _, item := range items {
		fmt.Fprintf(stdout, "problem: %s\nsuggestion: %s\n", item.problem, item.suggestion)
	}
	return 0
}

func collectDoctor(home string) ([]string, []finding) {
	var out []finding
	if strings.HasPrefix(buildRevision(), "unknown") {
		out = append(out, finding{"binary has no commit revision, so the running version cannot be traced", "build from a git checkout, or pass -ldflags \"-X main.revision=$(git rev-parse --short HEAD)\""})
	}
	resolved, err := homePath(home)
	if err == nil {
		err = homeguard.Check(resolved)
	}
	if err != nil {
		suggestion := "pass a writable --home"
		if homeguard.IsV1(err) {
			suggestion = "用 import-legacy 导入到新目录：" + homeguard.Usage
		}
		out = append(out, finding{err.Error(), suggestion})
		resolved = ""
	}
	var projects []model.Project
	var dbFindings []finding
	ctx := context.Background()
	if resolved == "" {
		out = append(out, finding{"database cannot be opened because the home is unavailable", "pass a writable --home"})
	} else {
		err = store.Inspect(absDB(resolved), func(db *store.Store) {
			v, verr := db.SchemaVersion(ctx)
			if verr != nil {
				dbFindings = append(dbFindings, finding{"migration version cannot be read: " + verr.Error(), "open this home with the current cardex binary so the migration table can be read"})
				return
			}
			active, activationErr := db.TierConventionActive(ctx)
			if activationErr != nil {
				dbFindings = append(dbFindings, finding{"tier activation receipt cannot be read: " + activationErr.Error(), "check the store with the current cardex binary"})
				return
			}
			if !active && v >= store.TierConventionSchema {
				dbFindings = append(dbFindings, finding{"database has no valid tier activation receipt", "validate the database and use a verified backup before retrying"})
				return
			}
			if !active {
				dbFindings = append(dbFindings, finding{store.ErrTierUpgradeRequired.Error(), "back up the existing home before activating the new tier convention"})
				return
			}
			var perr error
			projects, perr = db.ListProjects(ctx)
			if perr != nil {
				dbFindings = append(dbFindings, finding{"project scratch configuration cannot be read: " + perr.Error(), "open this home with the current cardex binary and run doctor again"})
			}
			dbFindings = append(dbFindings, channelFindings(db, resolved, false)...)
		})
		if err != nil {
			out = append(out, finding{"database cannot be inspected: " + err.Error(), "check the database or rerun doctor when the home is ready"})
		}
	}
	if resolved == "" || err != nil {
		out = append(out, finding{"migration version cannot be read because the database was unavailable", "pass a home with an initialized database"})
		dbFindings = channelFindings(nil, resolved, false)
		projects = nil
	}
	out = append(out, toolFindings()...)
	out = append(out, dbFindings...)
	var storage []string
	if resolved != "" {
		var warnings []finding
		storage, warnings = storageReport(resolved, projects)
		out = append(out, warnings...)
	}
	return storage, out
}

func storageReport(home string, projects []model.Project) ([]string, []finding) {
	layout := roots.Load(home)
	locs := layout.Locations()
	for _, p := range projects {
		if strings.TrimSpace(p.ScratchDir) == "" {
			continue
		}
		dir, ok := roots.ResolveDir(home, p.ScratchDir)
		if !ok {
			continue
		}
		locs = append(locs, roots.Location{Name: "scratch:" + p.ID, Path: dir})
	}
	var lines []string
	var warnings []finding
	for _, loc := range locs {
		info, err := roots.Volume(loc.Path)
		if err != nil {
			lines = append(lines, fmt.Sprintf("storage: name=%s path=%s volume= error=%s", loc.Name, loc.Path, err.Error()))
			warnings = append(warnings, finding{
				loc.Name + " directory " + loc.Path + " volume cannot be read: " + err.Error(),
				"create the directory on a mounted volume or fix the path",
			})
			continue
		}
		lines = append(lines, fmt.Sprintf("storage: name=%s path=%s volume=%s free=%d", loc.Name, loc.Path, info.Mount, info.Free))
		if loc.Name == "backups" && runtime.GOOS != "windows" {
			if linkErr := backupHardLinkProbe(loc.Path); linkErr != nil {
				lines[len(lines)-1] += " hardlinks=unavailable"
				warnings = append(warnings, finding{
					fmt.Sprintf("backups directory %s hard-link capability check failed: %v", loc.Path, linkErr),
					"create the backup directory on a volume that supports hard links",
				})
			} else {
				lines[len(lines)-1] += " hardlinks=ok"
			}
		}
		if roots.BelowFreeFloor(info.Free, roots.FreeWarnBytes) {
			warnings = append(warnings, finding{
				fmt.Sprintf("%s directory %s on volume %s has %d bytes free, below %d", loc.Name, loc.Path, info.Mount, info.Free, roots.FreeWarnBytes),
				"free space on that volume or point the directory at another disk",
			})
		}
	}
	return lines, warnings
}

var backupHardLinkProbe = func(dir string) error {
	for {
		_, err := os.Stat(dir)
		if err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if !os.IsNotExist(err) || parent == dir {
			return err
		}
		dir = parent
	}
	file, err := os.CreateTemp(dir, ".cardex-doctor-hardlink-")
	if err != nil {
		return err
	}
	source := file.Name()
	defer os.Remove(source)
	if err := file.Close(); err != nil {
		return err
	}
	target := source + ".link"
	if err := os.Link(source, target); err != nil {
		return err
	}
	defer os.Remove(target)
	return nil
}

func absDB(home string) string {
	return filepath.Join(home, "cardex.db")
}

func toolFindings() []finding {
	var out []finding
	out = append(out, gitFindings()...)
	out = append(out, sandboxFindings()...)
	return out
}

func gitFindings() []finding {
	if missing := lookupFinding("git", "install git and put it on PATH"); len(missing) != 0 {
		return missing
	}
	dir, err := os.MkdirTemp("", "cardex-doctor-git-")
	if err != nil {
		return []finding{{"git capability check could not create a temporary directory: " + err.Error(), "check the system temporary directory and rerun doctor"}}
	}
	defer os.RemoveAll(dir)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	env := proc.GitObjectScopeEnv(os.Environ())
	init := exec.CommandContext(ctx, "git", "init", "--bare", "--template=", ".")
	init.Dir, init.Env = dir, env
	if err := init.Run(); err != nil {
		return []finding{{"git capability check could not initialize a temporary repository: " + err.Error(), "check the Git installation and temporary directory, then rerun doctor"}}
	}
	probe := exec.CommandContext(ctx, "git", "--git-dir=.", "rev-parse", "--path-format=absolute", "--git-path", "index")
	probe.Dir, probe.Env = dir, env
	output, err := probe.Output()
	if err != nil || !filepath.IsAbs(strings.TrimSpace(string(output))) {
		return []finding{{
			"git does not support rev-parse --path-format=absolute required for candidate capture",
			"upgrade Git to 2.31 or later and rerun doctor",
		}}
	}
	return nil
}

func lookupFinding(name, suggestion string) []finding {
	if _, err := proc.LookPath(name, nil); err != nil {
		return []finding{{name + " is not on PATH", suggestion}}
	}
	return nil
}

func channelFindings(db *store.Store, home string, runProbes bool) []finding {
	items, _ := inspectChannelFindings(db, home, runProbes)
	return items
}

func writeHealthRecovery(w io.Writer, view model.ChannelHealthRecoveryView) {
	for _, state := range view {
		next := "-"
		if !state.NextProbeAt.IsZero() {
			next = state.NextProbeAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "channel=%s model=%s status=%s remaining=%s next_probe_at=%s probe_attempt=%s\n",
			state.Channel, state.Model, state.Status, state.Remaining.Round(time.Second), next, state.ProbeAttempt)
	}
}

func inspectChannelFindings(db *store.Store, home string, runProbes bool) ([]finding, model.ChannelHealthRecoveryView) {
	var out []finding
	if db == nil {
		out = append(out, finding{"channel config cannot be read", "pass a home with an initialized database"})
		for _, tier := range model.AllTiers() {
			out = append(out, tierFinding(tier))
		}
		return out, nil
	}
	ctx := context.Background()
	channels, err := db.ListChannels(ctx)
	if err != nil {
		out = append(out, finding{"channel config cannot be read: " + err.Error(), "check the channels table in cardex.db"})
		channels = nil
	}
	if err == nil {
		out = append(out, cliFindings(context.WithValue(ctx, loginProbeHomeKey{}, home), channels, runProbes)...)
	}
	h := positioning.Inspect(home, db)
	unapproved := approvalFindings(ctx, h)
	out = append(out, unapproved...)
	pos, perr := h.Current(ctx)
	if perr != nil {
		out = append(out, finding{"positioning table cannot be read: " + perr.Error(), "open the home with positioning.Open and approve a proposal"})
		pos = nil
	}
	// Before approval every tier is empty; the approval finding already says
	// what to do, so the three tier findings would only repeat it.
	for _, tier := range model.AllTiers() {
		if len(unapproved) == 0 && !tierAvailable(channels, pos, tier) {
			out = append(out, tierFinding(tier))
		}
	}
	recovery, err := loop.LoadHealthRecovery(ctx, db, channels, time.Now().UTC())
	if err != nil {
		out = append(out, finding{"model health history cannot be read: " + err.Error(), "check the channel events in cardex.db"})
	}
	for _, ch := range channels {
		if ch.Health == model.HealthDegraded {
			for _, name := range ch.Models {
				if !ch.HealthBlocksModel(name) {
					recovery = append(recovery, model.ModelHealthRecoveryState{Channel: ch.ID, Model: name, Status: "healthy"})
				}
			}
		}
		// cliFindings already explains ordinary channel-wide auth failures.
		if h := healthDiagnostic(ch); h.RecoveryCommand != "" &&
			(ch.Health == model.HealthDegraded || ch.CompatibleRuntimeHeld() || len(h.ScopedModels) != 0) {
			out = append(out, finding{
				"channel " + ch.ID + " " + h.description(),
				"after resolving the issue, run " + h.RecoveryCommand,
			})
		}
		if ch.Redline < 0 || ch.Redline > 1 {
			out = append(out, finding{
				fmt.Sprintf("channel %s redline %v is outside 0 through 1", ch.ID, ch.Redline),
				"run channel set --id " + ch.ID + " --redline with a value from 0 to 1 inclusive",
			})
		}
		for _, w := range ch.QuotaWindows {
			if !windowAccepted(w.Name, w.ResetRule) {
				out = append(out, finding{
					fmt.Sprintf("channel %s window %q is not accepted by the quota parser", ch.ID, w.Name),
					"use a window name of 5h, daily, weekly, or monthly",
				})
			}
		}
	}
	return out, recovery
}

func tierFinding(tier model.Tier) finding {
	return finding{
		fmt.Sprintf("tier %s has no healthy channel whose model the positioning table places on that tier", tier),
		"add a healthy channel and approve a positioning row whose tiers include " + string(tier),
	}
}

func tierAvailable(channels []model.Channel, pos []model.Positioning, tier model.Tier) bool {
	want := map[string]bool{}
	for _, row := range pos {
		for _, item := range row.Tiers {
			if item == tier && row.Model != "" {
				want[row.Model] = true
			}
		}
	}
	if len(want) == 0 {
		return false
	}
	for _, ch := range channels {
		if ch.CompatibleRuntimeHeld() {
			continue
		}
		for _, name := range ch.Models {
			if want[name] && !ch.HealthBlocksModel(name) {
				return true
			}
		}
	}
	return false
}

// windowAccepted asks the quota ledger whether it keeps this window.
// The parser drops unknown names and accepts every reset rule (unknown rules become rolling).
func windowAccepted(name, rule string) bool {
	led := quota.New()
	led.Configure(model.Channel{
		ID: "doctor-probe",
		QuotaWindows: []model.QuotaWindow{{
			Name:        name,
			ResetRule:   rule,
			LimitTokens: 1,
			ResetAt:     time.Unix(0, 0).UTC(),
		}},
	})
	est, err := led.Remaining(context.Background(), "doctor-probe")
	return err == nil && !est.Unknown
}

// approvalFindings reports a table that is shown but not routed: the scheduler
// dispatches only from an approved positioning table.
func approvalFindings(ctx context.Context, h *positioning.Home) []finding {
	ok, err := h.Approved(ctx)
	if err != nil || ok {
		return nil
	}
	hint := "run cardex positioning propose, then cardex positioning approve <id>"
	if pending, perr := h.Pending(); perr == nil && len(pending) > 0 {
		hint = "approve the waiting proposal: cardex positioning approve " + pending[0].ID
	}
	return []finding{{"no positioning table is approved, so no card is dispatched", hint}}
}
