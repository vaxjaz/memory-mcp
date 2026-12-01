package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/vaxjaz/memory-mcp/internal/memory"
)

// legacyProbeSuffix marks a retired pre-schema8 tool-probes.json kept beside
// the data directory during an upgrade; its rules no longer participate.
const legacyProbeSuffix = ".pre-schema8"

func Run(ctx context.Context, args []string) error {
	cmd := args[0]
	if cmd == "adapters" {
		return json.NewEncoder(os.Stdout).Encode(Adapters())
	}
	// An explicit help request shows the reference of this command on stdout.
	for _, a := range args[1:] {
		if a == "--help" || a == "-h" {
			writeUsage(os.Stdout, cmd)
			return nil
		}
	}
	fs, o := newFlags(cmd)
	host, dir, config, project, scope, serverName := o.host, o.dir, o.config, o.project, o.scope, o.serverName
	enableWakeup, disableWakeup, reviews, dry, checkText := o.enableWakeup, o.disableWakeup, o.reviews, o.dry, o.checkText
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err = fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	// Read after the parse: these are the options only doctor binds.
	session, probeFile, expectedRecord, expectedCue, challengeID, doctorOut := *o.session, *o.probeFile, *o.expectedRecord, *o.expectedCue, *o.challengeID, *o.doctorOut
	if challengeID != "" && probeFile != "" {
		return errors.New("--challenge and --probe are separate read-only checks")
	}
	if expectedRecord != "" && probeFile == "" || expectedCue != "" && expectedRecord == "" {
		return errors.New("--expect requires --probe and --expect-cue requires --expect")
	}
	if *host == "" && cmd != "doctor" {
		return errors.New("explicit --host required; identify the actual client and read docs/AGENT_INSTALL.md")
	}
	// Preserve the original read-only doctor default for existing ZCode scripts.
	// Installation and event processing always require an explicit actual host.
	if *host == "" && cmd == "doctor" {
		*host = "zcode"
	}
	adapter := Adapter{}
	if *host != "" {
		adapter, err = AdapterFor(*host)
		if err != nil {
			return err
		}
	}
	if *config == "" && *host != "" {
		*config = adapter.DefaultConfig(home)
	}
	if *config != "" {
		*config, err = filepath.Abs(*config)
		if err != nil {
			return err
		}
	}
	if cmd == "setup" {
		exe, er := os.Executable()
		if er != nil {
			return er
		}
		r, er := Setup(ctx, SetupOptions{Host: *host, Config: *config, DataDir: *dir, Project: *project, Scope: *scope, Binary: exe, ServerName: *serverName, DryRun: *dry, EnableWakeup: *enableWakeup, DisableWakeup: *disableWakeup})
		if er != nil {
			return er
		}
		return json.NewEncoder(os.Stdout).Encode(r)
	}
	// Hooks fail open, including database/permission errors; diagnostics go to stderr.
	fail := func(e error) error {
		if cmd == "hook" {
			fmt.Fprintln(os.Stderr, "memory-mcp hook:", e)
			fmt.Fprintln(os.Stdout, "{}")
			return nil
		}
		return e
	}
	if *dir == "" {
		*dir, err = memory.DefaultDir()
		if err != nil {
			return fail(err)
		}
	}
	if challengeID != "" {
		store, err := memory.OpenReadOnly(*dir)
		if err != nil {
			return err
		}
		defer store.Close()
		status, err := store.ExperienceChallengeStatus(ctx, challengeID)
		if err != nil {
			return err
		}
		if *scope != "" && status.Scope != *scope || session != "" && status.Session != session {
			return errors.New("challenge does not match the requested scope or session")
		}
		if doctorOut != "" {
			return saveDoctorReport(doctorOut, status)
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(status)
	}
	if probeFile != "" {
		return runProbeCheck(ctx, probeCheckOptions{File: probeFile, Adapter: adapter, Config: *config, Dir: *dir,
			Project: *project, Scope: *scope, Server: *serverName, Session: session, Expect: expectedRecord, Cue: expectedCue, Out: doctorOut})
	}
	openStore := memory.Open
	if cmd == "hook" {
		openStore = memory.OpenForHook
	}
	store, err := openStore(*dir)
	if err != nil {
		return fail(err)
	}
	defer store.Close()
	if cmd == "doctor" {
		r, er := store.HookDiagnostics(ctx, session)
		if er != nil {
			return er
		}
		r["data_dir"] = store.Dir
		r["config"] = *config
		r["host_runtime_connected"] = "not determined by configuration files"
		c := map[string]any{}
		if *host != "" {
			var readErr error
			c, _, _, readErr = readAdapterConfig(adapter, *config)
			if readErr != nil {
				return readErr
			}
		}
		r["host"] = *host
		r["hook_trust_required"] = adapter.RequiresTrust
		r["hooks_config"] = adapter.DefaultHooks(*config)
		r["protocol_validation"] = adapter.Validation
		r["native_event_verified"] = false
		r["native_event_verification"] = "requires matching these receipts to an actual client session; manual replay also creates receipts"
		receipts, readErr := store.HookAdapterDiagnostics(ctx, *host)
		if readErr != nil {
			return readErr
		}
		r["adapter_receipts"] = receipts
		_, statErr := os.Stat(*config)
		r["config_exists"] = statErr == nil
		services := configuredMemoryServices(c, store.Dir)
		r["memory_services"] = services
		probes, probeErr := loadProbeConfig(store.Dir)
		r["probe_config_path"] = filepath.Join(store.Dir, probeConfigName)
		r["probe_config_valid"] = probeErr == nil
		if probeErr != nil {
			r["probe_config_error"] = probeErr.Error()
		} else {
			// Until setup writes the default tools into the file they are in
			// effect but not listed there.
			if _, statErr := os.Stat(r["probe_config_path"].(string)); statErr != nil {
				r["probe_config_missing"] = true
			}
			if probes.toolsImplicit {
				r["probe_tools_implicit"] = true
				r["probe_tools_next"] = "Run setup to write the default tool rules into tool-probes.json, where they can be edited."
			}
			if *scope != "" {
				r["custom_probe_rules"] = len(probes.Projects[*scope])
				r["probe_context_fact_rules"] = probes.observationCount(*scope)
				r["probe_surface"] = probes.surface(*scope)
			}
		}
		inspectManagedWorkflow(r, c, services, *host, *config, *serverName, probes, "")
		if probeErr != nil {
			r["configuration_consistent"] = false
		}
		bindings, er := store.HookBindings(ctx)
		if er != nil {
			return er
		}
		r["bindings"] = bindings
		if *project != "" {
			resolved, er := store.HookResolve(ctx, *project)
			r["project"] = *project
			r["resolved_scope"] = resolved
			r["binding_verified"] = er == nil && (*scope == "" || resolved == *scope)
			if er != nil {
				r["binding_error"] = er.Error()
			}
			if *scope != "" && resolved != *scope {
				r["binding_error"] = "resolved scope does not match expected scope"
			}
		}
		if *reviews {
			if *scope == "" {
				return errors.New("doctor --reviews requires --scope")
			}
			yes := true
			p, er := store.SearchPage(ctx, memory.SearchInput{Scope: *scope, NeedsReview: &yes, Limit: 30})
			if er != nil {
				return er
			}
			r["review_queue"] = p
		}
		if *scope != "" {
			trial, er := store.ExperienceTrialEnabled(ctx, *scope)
			if er != nil {
				return er
			}
			r["wakeup_enabled"] = trial
			items, indexErr := store.Experiences(ctx, *scope)
			// Only admitted experiences may interrupt; the others wait or stay quiet.
			inactive, er := store.InactiveRoots(ctx, *scope)
			if er != nil {
				return er
			}
			caseCount, referenceCount, inactiveCount, waiting := 0, 0, 0, map[string]int{}
			for _, item := range items {
				// A cleanup archived or superseded this record: it is neither eligible nor waiting.
				if inactive[item.RootID] {
					inactiveCount++
					continue
				}
				if item.Profile.Experience != nil {
					switch item.RecallState {
					case memory.RecallPending, memory.RecallShadow, memory.RecallSilent:
						waiting[memory.RecallStateName(item.RecallState)]++
					default:
						caseCount++
					}
				}
				if item.Profile.Agreement != nil {
					referenceCount++
				}
			}
			quiet := waiting["pending"] + waiting["shadow"] + waiting["silent"]
			index := map[string]any{"available": indexErr == nil, "eligible_cases": caseCount, "eligible_references": referenceCount,
				"pending_cases": waiting["pending"], "shadow_cases": waiting["shadow"], "silent_cases": waiting["silent"],
				"inactive_cases":   inactiveCount,
				"experience_total": len(items), "eligible_total": len(items) - quiet, "cold_start": indexErr == nil && len(items) == 0}
			if indexErr != nil {
				index["error"] = indexErr.Error()
			}
			r["experience_index"] = index
			if unreachable, er := UnreachableCues(ctx, store, *scope); er == nil {
				r["unreachable_cues"] = unreachable
			} else {
				return er
			}
			m, er := store.Maintenance(ctx, *scope)
			if er != nil {
				return er
			}
			r["maintenance"] = m
		}
		if *checkText {
			audit, er := store.AuditText(ctx)
			if er != nil {
				return er
			}
			r["text_integrity"] = audit
		}
		// Pre-schema8 probe registrations cannot be converted mechanically;
		// surface leftovers so the missing custom wakeup rules are visible
		// instead of silently absent.
		if leftovers, le := filepath.Glob(filepath.Join(store.Dir, "*"+legacyProbeSuffix)); le == nil && len(leftovers) > 0 {
			names := make([]string, 0, len(leftovers))
			for _, item := range leftovers {
				names = append(names, filepath.Base(item))
			}
			r["legacy_probe_config_files"] = names
			r["legacy_probe_config_next"] = "The pre-schema8 probe format is not converted automatically. Re-register this project's custom tools with the current fields format, verify with doctor --probe, then remove the leftover file."
		}
		if doctorOut != "" {
			return saveDoctorReport(doctorOut, r)
		}
		return json.NewEncoder(os.Stdout).Encode(r)
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 1024*1024+1))
	if err != nil {
		return fail(err)
	}
	if len(raw) > 1024*1024 {
		return fail(errors.New("hook input exceeds 1 MiB"))
	}
	e, err := adapter.Decode(raw)
	if err != nil {
		return fail(err)
	}
	deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r, er := (Runtime{Host: *host, Store: store, ServerName: *serverName}).Handle(deadline, e)
	if er != nil {
		_ = store.HookLog(ctx, e.Name, "", e.Session, "failed", er.Error())
		return fail(er)
	}
	emission, _ := r["_cue_emission"].(string)
	delete(r, "_cue_emission")
	response, err := adapter.Encode(e, r)
	if err != nil {
		_ = store.FinishCueEmission(ctx, emission, false)
		return fail(err)
	}
	if len(response.Stdout) > 0 {
		if _, err = os.Stdout.Write(response.Stdout); err != nil {
			_ = store.FinishCueEmission(ctx, emission, false)
			return err
		}
	}
	if err = store.FinishCueEmission(ctx, emission, true); err != nil {
		return err
	}
	if response.Stderr != "" {
		fmt.Fprintln(os.Stderr, response.Stderr)
	}
	if response.ExitCode != 0 {
		return &HookExitError{Code: response.ExitCode}
	}
	return nil
}

func canonicalForDoctor(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	a, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		a = strings.ToLower(a)
	}
	return filepath.Clean(a), nil
}

// saveDoctorReport is what --out does for every report of this command, the
// full one and the challenge and probe reports alike: the report goes to a
// new file and stdout keeps only its path, so a host that truncates tool
// output cannot cut it. An existing file is never replaced.
func saveDoctorReport(path string, report any) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(f)
	encoder.SetIndent("", "  ")
	if err = encoder.Encode(report); err == nil {
		err = f.Close()
	} else {
		_ = f.Close()
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stdout, "Saved doctor report to", path)
	return nil
}
