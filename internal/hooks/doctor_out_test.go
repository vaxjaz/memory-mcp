package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --out is an option of the doctor command, so it applies to every report the
// command produces. A probe or challenge report that went to stdout while the
// caller believed it was in a file would be cut by host output truncation
// exactly like the full report.
func TestDoctorOutAppliesToEveryReport(t *testing.T) {
	s, _, p := trialFixture(t)
	found, err := s.MatchExperiences(testCtx, "project:demo", "LYN 创建准入")
	if err != nil || len(found) != 1 {
		t.Fatal(found, err)
	}
	id := found[0].ID
	if err := s.ExperienceStartTurn(testCtx, "zcode", "project:demo", "out-test", "t1", "e1"); err != nil {
		t.Fatal(err)
	}
	challenge, err := s.ChallengeExperience(testCtx, "zcode", "project:demo", "out-test", "t1", p, found)
	if err != nil || challenge.ID == "" {
		t.Fatal("challenge was not created", challenge.ID, err)
	}
	root := t.TempDir()
	config := filepath.Join(root, "config.json")
	if err := os.WriteFile(config, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	// The probe reports whether the client routes the tool, so it needs a real configuration.
	if _, err := Setup(testCtx, SetupOptions{Host: "zcode", Config: config, DataDir: s.Dir, Project: p, Scope: "project:demo", Binary: filepath.Join(root, "memory-mcp")}); err != nil {
		t.Fatal(err)
	}
	event, _ := json.Marshal(map[string]any{"tool_name": "Grep", "tool_input": map[string]any{"pattern": "LYN 创建准入"}, "cwd": p})
	sample := filepath.Join(root, "event.json")
	if err := os.WriteFile(sample, event, 0600); err != nil {
		t.Fatal(err)
	}
	probe := []string{"doctor", "--host", "zcode", "--config", config, "--data-dir", s.Dir, "--project", p, "--scope", "project:demo",
		"--probe", sample, "--expect", id, "--expect-cue", "admission"}
	saved := func(name string, args []string) map[string]any {
		t.Helper()
		out := filepath.Join(root, "report-"+name+".json")
		stdout := captureDoctorStdout(t, append(append([]string(nil), args...), "--out", out))
		if strings.TrimSpace(string(stdout)) != "Saved doctor report to "+out {
			t.Fatal("stdout holds more than the path", string(stdout))
		}
		raw, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		var report map[string]any
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatal("saved report is not JSON", err)
		}
		// An existing file is never replaced.
		if err := Run(testCtx, append(append([]string(nil), args...), "--out", out)); err == nil {
			t.Fatal("an existing report file was replaced")
		}
		if again, _ := os.ReadFile(out); string(again) != string(raw) {
			t.Fatal("the existing report changed")
		}
		return report
	}
	if report := saved("probe", probe); report["outcome"] != "direct_match" {
		t.Fatal("probe report was not saved", report)
	}
	challengeArgs := []string{"doctor", "--data-dir", s.Dir, "--challenge", challenge.ID}
	if report := saved("challenge", challengeArgs); report["challenge_id"] != challenge.ID || report["stage"] == "" {
		t.Fatal("challenge report was not saved", report)
	}
	// Without --out both reports still go to stdout.
	for label, args := range map[string][]string{"probe": probe, "challenge": challengeArgs} {
		stdout := captureDoctorStdout(t, args)
		var report map[string]any
		if err := json.Unmarshal(stdout, &report); err != nil || report["outcome"] == nil && report["stage"] == nil {
			t.Fatal("the "+label+" report is not printed", string(stdout), err)
		}
	}
}
