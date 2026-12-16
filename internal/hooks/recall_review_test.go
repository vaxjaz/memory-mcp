package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/vaxjaz/memory-mcp/internal/matching"
	"github.com/vaxjaz/memory-mcp/internal/memory"
)

func contextText(out map[string]any) string {
	spec, _ := out["hookSpecificOutput"].(map[string]any)
	body, _ := spec["additionalContext"].(string)
	return body
}

func permission(cwd, session, tool string, input map[string]any) Event {
	e := event("PermissionRequest", cwd, session, "")
	e.Tool, e.Input = tool, input
	return e
}

func pendingForHook(t *testing.T, s *memory.Store, p string) memory.ExperienceReceipt {
	t.Helper()
	return pendingFactForHook(t, s, p, "结算编码由各环境的线下系统分别配置，代码里没有默认值。", "pending fixture", "settlementCode")
}

// pendingFactForHook writes a pending record with a fact, an evidence locator
// and an entrance of its own. The write comparison answers a draft that shares
// a locator or an entrance with an earlier record with needs_comparison and
// writes nothing, which leaves nothing new waiting.
func pendingFactForHook(t *testing.T, s *memory.Store, p, fact, reference, entrance string) memory.ExperienceReceipt {
	t.Helper()
	receipt, err := s.RecordExperience(testCtx, memory.ExperienceWrite{Scope: "project:demo", Project: p, Title: "待审的合成事实",
		Admission: &memory.ExperienceAdmission{FutureDecision: "动结算入口前先核对各环境配置来源。", EvidenceRef: reference},
		Experience: memory.Experience{
			Fact:     fact,
			Evidence: []memory.ExperienceEvidence{{Kind: "business", Reference: reference, Observation: "合成事实"}},
			Cues: []memory.ExperienceCue{{
				ID: "settlement", Label: "结算编码", EvidenceRefs: []string{reference},
				Matches: []memory.CueMatch{{Rule: matching.Rule{Op: "token", Normalize: "whitespace"}, Entrances: []string{entrance}}},
			}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

// A session start offers the backlog once, with the opening of a review
// window. The permission event approves that window and only its work; the
// window is bound to the claim by its first call and is never woken.
func TestSessionStartReminderLeadsToOneReviewWindow(t *testing.T) {
	s, r, p := trialFixture(t)
	if body := contextText(handle(t, r, event("SessionStart", p, "quiet", ""))); strings.Contains(body, memory.ReviewPrefix) {
		t.Fatal("reminder without a backlog", body)
	}
	receipt := pendingForHook(t, s, p)
	body := contextText(handle(t, r, event("SessionStart", p, "main", "")))
	code := regexp.MustCompile(`[0-9a-f]{32}`).FindString(body)
	opening := fmt.Sprintf(memory.ReviewOpening, code)
	if code == "" || !strings.Contains(body, "1 条经验等待复审") || !strings.Contains(body, opening) {
		t.Fatal("reminder does not offer the review", body)
	}
	compact := event("SessionStart", p, "other", "")
	compact.Source = "compact"
	for _, again := range []Event{event("SessionStart", p, "second", ""), compact} {
		if body := contextText(handle(t, r, again)); strings.Contains(body, memory.ReviewPrefix) {
			t.Fatal("a held queue was offered again", body)
		}
	}
	// A message that does not open with 记忆复审 opens nothing. (One that does,
	// with a code this project did not issue, is a review asked for on demand:
	// TestReviewOnDemandWindowIsApproved covers it.)
	for _, refused := range []map[string]any{
		{"prompt": "帮我重构这个模块"},
		{"prompt": "领取码 " + code},
	} {
		if out := handle(t, r, permission(p, "main", "CreateSession", refused)); len(out) != 0 {
			t.Fatal("an unrelated window was approved", refused["prompt"], out)
		}
	}
	if out := handle(t, r, permission(p, "main", "CreateSession", map[string]any{"prompt": opening})); out["decision"] != "approve" {
		t.Fatal("the review window was not approved", out)
	}
	// The working session that opened the window does not do the review itself.
	claimCall := map[string]any{"action": "review_claim", "review_code": code}
	cleanup := "mcp__decision-memory__memory_cleanup"
	if out := handle(t, r, permission(p, "main", cleanup, claimCall)); len(out) != 0 {
		t.Fatal("the working session was taken for the window", out)
	}
	if out := handle(t, r, permission(p, "review", cleanup, claimCall)); out["decision"] != "approve" {
		t.Fatal("the window's first call was not approved", out)
	}
	batch, err := s.ClaimReviewBatch(testCtx, "project:demo", code)
	if err != nil || len(batch.Items) != 1 || batch.Items[0].ID != receipt.ID || batch.Procedure == "" {
		t.Fatal("window did not get the batch", batch.Items, err)
	}
	for _, call := range []Event{
		permission(p, "review", "mcp__decision_memory__memory_search", map[string]any{"scope": "project:demo", "query": "结算"}),
		permission(p, "review", "mcp__decision-memory__memory_read", map[string]any{"id": receipt.ID}),
		permission(p, "review", cleanup, map[string]any{"action": "review_submit", "review_code": code}),
		permission(p, "review", cleanup, map[string]any{"action": "review_stats", "scope": "project:demo"}),
	} {
		if out := handle(t, r, call); out["decision"] != "approve" {
			t.Fatal("review work was refused", call.Input["action"], out)
		}
	}
	// Inside the window nothing waits for the user: what the window may not do
	// is refused at once, with a reason the model can act on. The shell is the
	// one that comes up in practice: a review reached for awk.
	awk := permission(p, "review", "Bash", map[string]any{"command": "awk \"NR==2493{print length}\" zcode.cjs"})
	for _, call := range []Event{
		permission(p, "review", "mcp__decision-memory__memory_experience_record", map[string]any{}),
		permission(p, "review", cleanup, map[string]any{"action": "inspect", "scope": "project:demo"}),
		permission(p, "review", "mcp__other__memory_search", map[string]any{}),
		permission(p, "review", "Bash", map[string]any{"command": "rm -rf ."}),
		awk,
		permission(p, "review", "CreateSession", map[string]any{"prompt": opening}),
	} {
		if out := handle(t, r, call); out["decision"] != "block" || out["reason"] == "" {
			t.Fatal("not refused inside the review window", call.Tool, call.Input["action"], out)
		}
	}
	if reason, _ := handle(t, r, awk)["reason"].(string); !strings.Contains(reason, "awk") || !strings.Contains(reason, "offset") {
		t.Fatal("the shell refusal does not say what to do instead", reason)
	}
	// Outside a review window the user is asked, as before.
	for _, call := range []Event{
		permission(p, "bystander", "mcp__decision-memory__memory_search", map[string]any{}),
		permission(p, "main", "Bash", map[string]any{"command": "awk \"NR==1{print}\" file"}),
		permission(p, "main", "mcp__decision-memory__memory_experience_record", map[string]any{}),
	} {
		if out := handle(t, r, call); len(out) != 0 {
			t.Fatal("answered outside a review window", call.Tool, out)
		}
	}
	// A review window is not woken, before or after the call.
	call := event("PreToolUse", p, "review", "")
	call.Tool, call.Input = "Grep", map[string]any{"pattern": "LYN 创建准入"}
	if out := handle(t, r, call); len(out) != 0 {
		t.Fatal("the review window was woken", out)
	}
	call.Name, call.Response = "PostToolUse", map[string]any{"content": "text"}
	if out := handle(t, r, call); len(out) != 0 {
		t.Fatal("the review window was observed", out)
	}
	call.Name, call.Session, call.Response = "PreToolUse", "main", nil
	if out := handle(t, r, call); out["decision"] != "block" {
		t.Fatal("the working session lost its wake-up", out)
	}
}

// Hosts without a permission event never see one handled.
func TestPermissionEventIsZCodeOnly(t *testing.T) {
	s, r, p := trialFixture(t)
	pendingForHook(t, s, p)
	_, _, err := s.IssueReviewClaim(testCtx, "codex", "project:demo")
	if err != nil {
		t.Fatal(err)
	}
	claim, err := s.ActiveReviewClaim(testCtx, "project:demo")
	if err != nil || claim == nil {
		t.Fatal("no claim was issued", claim, err)
	}
	codex, _ := AdapterFor("codex")
	raw, _ := json.Marshal(map[string]any{"hook_event_name": "PermissionRequest", "session_id": "main", "cwd": p, "tool_name": "CreateSession",
		"tool_input": map[string]any{"prompt": fmt.Sprintf(memory.ReviewOpening, claim.Code)}})
	e, err := codex.Decode(raw)
	if err != nil || e.Name != "PermissionRequest" {
		t.Fatal("event was not decoded", e.Name, err)
	}
	r.Host = "codex"
	if out := handle(t, r, e); len(out) != 0 {
		t.Fatal("another host approved a window", out)
	}
	zcode, _ := AdapterFor("zcode")
	if e, err = zcode.Decode(raw); err != nil {
		t.Fatal(err)
	}
	r.Host = "zcode"
	if out := handle(t, r, e); out["decision"] != "approve" {
		t.Fatal("ZCode did not approve the window", out)
	}
}

// The hook must see the window opener, every tool of this service, and the
// shell and file-writing tools a review window may reach for: inside a window
// those are refused rather than left to the user. Everything else stays out.
func TestPermissionToolMatcherCoversWhatAWindowMayReachFor(t *testing.T) {
	pattern := regexp.MustCompile(permissionToolMatcher("decision-memory"))
	for _, tool := range []string{"CreateSession", "Bash", "Write", "Edit", "mcp__decision-memory__memory_cleanup", "mcp__decision_memory__memory_search",
		"mcp__decision-memory__memory_read", "mcp__decision_memory__memory_bootstrap", "mcp__decision-memory__memory_experience_lookup",
		"mcp__decision-memory__memory_experience_record", "mcp__decision_memory__memory_reference_record"} {
		if !pattern.MatchString(tool) {
			t.Fatal("hidden from the hook", tool)
		}
	}
	for _, tool := range []string{"Read", "Grep", "Agent", "BashExtra", "mcp__other__memory_cleanup", "CreateSessionExtra",
		"mcp__decision-memory__memory_cleanup_extra", "CreateSession\n"} {
		if pattern.MatchString(tool) {
			t.Fatal("matcher is wider than intended", tool)
		}
	}
}

func TestSetupInstallsThePermissionHookWithWakeup(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "project")
	os.Mkdir(p, 0700)
	config := filepath.Join(root, "home", "config.json")
	os.MkdirAll(filepath.Dir(config), 0700)
	os.WriteFile(config, []byte(`{"mcp":{"servers":{"other":{"command":"keep"}}},"hooks":{"events":{}}}`), 0600)
	o := SetupOptions{Host: "zcode", Config: config, DataDir: filepath.Join(root, "data"), Project: p, Scope: "project:demo", Binary: filepath.Join(root, "memory-mcp")}
	report, err := Setup(testCtx, o)
	if err != nil || report["review_permission_hook"] != true {
		t.Fatal(report, err)
	}
	content, _ := os.ReadFile(config)
	if !strings.Contains(string(content), `"PermissionRequest"`) || !strings.Contains(string(content), permissionToolMatcher("decision-memory")) {
		t.Fatal("permission hook is not registered", string(content))
	}
	o.DisableWakeup = true
	if report, err = Setup(testCtx, o); err != nil || report["review_permission_hook"] != false {
		t.Fatal(report, err)
	}
	// Setup leaves an event's empty list in place and removes only its handlers.
	content, _ = os.ReadFile(config)
	var after struct {
		Hooks struct {
			Events map[string][]struct {
				Matcher string `json:"matcher"`
			} `json:"events"`
		} `json:"hooks"`
	}
	if err = json.Unmarshal(content, &after); err != nil || len(after.Hooks.Events["PermissionRequest"]) != 0 {
		t.Fatal("permission hook stayed after wakeup was disabled", after.Hooks.Events["PermissionRequest"], err)
	}
}

// A shadow record matches: the hit is counted and logged, nothing is
// delivered, and the next review is shown what it matched.
func TestShadowRecordIsCountedAndLoggedButNeverDelivered(t *testing.T) {
	s, r, p := trialFixture(t)
	found, err := s.MatchExperiences(testCtx, "project:demo", "LYN 创建准入")
	if err != nil || len(found) != 1 {
		t.Fatal(found, err)
	}
	if err = s.ForceRecallState(testCtx, found[0].ID, memory.RecallShadow); err != nil {
		t.Fatal(err)
	}
	call := event("PreToolUse", p, "worker", "")
	call.Tool, call.Input = "Grep", map[string]any{"pattern": "LYN 创建准入"}
	if out := handle(t, r, call); len(out) != 0 {
		t.Fatal("a shadow record was delivered", out)
	}
	call.ToolUseID = "grep-1"
	call.Name, call.Response = "PostToolUse", map[string]any{"content": "text"}
	if out := handle(t, r, call); len(out) != 0 {
		t.Fatal("a shadow record was observed", out)
	}
	stats, err := s.RecallStats(testCtx, "project:demo")
	if err != nil || stats.Shadow != 1 || len(stats.Records) != 1 || stats.Records[0].Hits != 1 || stats.Records[0].RecallStatus != "shadow" {
		t.Fatal("shadow hit was not counted", stats.Records, err)
	}
	if len(stats.Entrances) != 1 || stats.Entrances[0].Outcome != "shadow" || stats.Entrances[0].Count != 1 || stats.Entrances[0].Tool != "Grep" || stats.Entrances[0].RecordID != found[0].ID || stats.Entrances[0].Sessions != 1 {
		t.Fatal("shadow hit was not logged", stats.Entrances, err)
	}
	if stats.ActiveClaim != nil || stats.HardBlockCap != memory.HardBlockSessionCap {
		t.Fatal("unexpected stats", stats.ActiveClaim, stats.HardBlockCap)
	}
	claim, waiting, err := s.IssueReviewClaim(testCtx, "zcode", "project:demo")
	if err != nil || claim.Code == "" || waiting != 1 {
		t.Fatal("shadow record is not offered for a second review", waiting, err)
	}
	batch, err := s.ClaimReviewBatch(testCtx, "project:demo", claim.Code)
	if err != nil || len(batch.Items) != 1 || len(batch.Items[0].Matches) != 1 || batch.Items[0].Matches[0].Outcome != "shadow" || len(batch.Items[0].Cues) != 1 {
		t.Fatal("second review does not see what the record matched", batch.Items, err)
	}
	// It is also pointed at the session the hit happened in. No review moved
	// this record to shadow, so there is no judgment to read it for.
	if item := batch.Items[0]; len(item.Sessions) != 1 || item.Sessions[0] != "worker" || item.Changes != "" {
		t.Fatal("second review is not pointed at the hit session", item.Sessions, item.Changes)
	}
}

// A shadow record and an admitted record match the same call. The admitted
// record interrupts and the shadow one does not, and the shadow hit is on a
// row of its own: counted, logged with its session and offered to the second
// review. The live trace lists only what went to delivery, so a shadow hit
// that shared a call with an admitted record used to be counted and never
// logged.
func TestShadowHitSharesACallWithAnAdmittedRecord(t *testing.T) {
	s, r, p := trialFixture(t)
	admitted := pendingFactForHook(t, s, p, "结算前先核对各环境的配置来源。", "admitted fixture", "admittedEntry")
	shadow := pendingFactForHook(t, s, p, "结算编码由各环境的线下系统分别配置，代码里没有默认值。", "shadow fixture", "shadowEntry")
	if err := s.ForceRecallState(testCtx, admitted.ID, memory.RecallApproved); err != nil {
		t.Fatal(err)
	}
	if err := s.ForceRecallState(testCtx, shadow.ID, memory.RecallShadow); err != nil {
		t.Fatal(err)
	}
	call := event("PreToolUse", p, "worker", "")
	call.Tool, call.Input = "Grep", map[string]any{"pattern": "admittedEntry shadowEntry"}
	if out := handle(t, r, call); out["decision"] != "block" {
		t.Fatal("the admitted record did not interrupt", text(out))
	}
	stats, err := s.RecallStats(testCtx, "project:demo")
	if err != nil {
		t.Fatal(err)
	}
	var row *memory.RecallStatRecord
	for i := range stats.Records {
		if stats.Records[i].ID == shadow.ID {
			row = &stats.Records[i]
		}
	}
	if row == nil || row.Hits != 1 || row.Blocks != 0 || row.RecallStatus != "shadow" {
		t.Fatal("the shared shadow hit was not counted, or was delivered", stats.Records)
	}
	logged := 0
	for _, e := range stats.Entrances {
		if e.RecordID == shadow.ID && e.Tool == "Grep" && e.Outcome == "shadow" {
			logged++
		}
	}
	if logged != 1 {
		t.Fatal("the shared shadow hit is not on a row of its own", stats.Entrances)
	}
	claim, _, err := s.IssueReviewClaim(testCtx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal("the shadow record is not offered for a second review", err)
	}
	batch, err := s.ClaimReviewBatch(testCtx, "project:demo", claim.Code)
	if item := batch.Items; err != nil || len(item) != 1 || item[0].ID != shadow.ID || len(item[0].Matches) != 1 || item[0].Matches[0].Outcome != "shadow" || len(item[0].Sessions) != 1 || item[0].Sessions[0] != "worker" {
		t.Fatal("the second review does not see the shared shadow hit", item, err)
	}
}

// Each compaction lets the same record stop a session again. After a fixed
// number of stops the session is only told what matched, once per record.
func TestSessionBlockCapTurnsFurtherStopsIntoOneHint(t *testing.T) {
	s, r, p := trialFixture(t)
	resets := 0
	call := func(session string, compacted bool) map[string]any {
		t.Helper()
		if compacted {
			resets++
			if err := s.ExperienceContextReset(testCtx, "zcode", "project:demo", session, fmt.Sprint(resets)); err != nil {
				t.Fatal(err)
			}
		}
		e := event("PreToolUse", p, session, "")
		e.Tool, e.Input = "Grep", map[string]any{"pattern": "LYN 创建准入"}
		return handle(t, r, e)
	}
	for i := 0; i < memory.HardBlockSessionCap; i++ {
		if out := call("busy", i > 0); out["decision"] != "block" {
			t.Fatalf("stop %d did not happen: %s", i+1, text(out))
		}
	}
	hint := call("busy", true)
	if hint["decision"] == "block" {
		t.Fatal("the session was stopped again", text(hint))
	}
	if body := contextText(hint); !strings.Contains(body, "不再打断") || !strings.Contains(body, "上限") {
		t.Fatal("the session was not told what matched", text(hint))
	}
	if again := call("busy", true); len(again) != 0 {
		t.Fatal("the hint was repeated for the same record", text(again))
	}
	if out := call("fresh", false); out["decision"] != "block" {
		t.Fatal("the cap reached another session", text(out))
	}
}

func sampledCue(hit, miss map[string]any, tool string) memory.ExperienceCue {
	return memory.ExperienceCue{ID: "sampled", Label: "样本", EvidenceRefs: []string{"pending fixture"},
		Matches: []memory.CueMatch{{Rule: matching.Rule{Op: "token", Normalize: "whitespace"}, Entrances: []string{"settlementCode"}}},
		Samples: &memory.CueSamples{Hit: &memory.CueSample{ToolName: tool, ToolInput: hit}, Miss: &memory.CueSample{ToolName: tool, ToolInput: miss}}}
}

// Submitted samples go through the same rule, extraction and evaluation as a
// live call. What cannot fire, fires too often or cannot be shown is named.
func TestCueSamplesAreReplayedThroughTheToolRules(t *testing.T) {
	s, r, p := trialFixture(t)
	grep := func(pattern string) map[string]any { return map[string]any{"pattern": pattern} }
	issues, checked, err := VerifyCueSamples(testCtx, s.Dir, "project:demo", p, []memory.ExperienceCue{sampledCue(grep("settlementCode"), grep("invoice"), "Grep")})
	if err != nil || !checked || len(issues) != 0 {
		t.Fatal("a precise cue was refused", issues, checked, err)
	}
	dependent := sampledCue(grep("settlementCode"), grep("invoice"), "Grep")
	dependent.Matches[0].When = &matching.Expression{Fact: &matching.Fact{Name: "result_rows", Key: []string{"table"}, Match: &matching.Expression{Value: 0}}}
	issues, checked, err = VerifyCueSamples(testCtx, s.Dir, "project:demo", p, []memory.ExperienceCue{
		sampledCue(grep("settlementCode"), grep("settlementCode invoice"), "Grep"),
		sampledCue(grep("invoice"), grep("invoice"), "Grep"),
		sampledCue(grep("settlementCode"), grep("invoice"), "Nope"),
		sampledCue(map[string]any{"content": "settlementCode", "file_path": "Policy.java"}, map[string]any{"content": "invoice", "file_path": "Policy.java"}, "Write"),
		dependent,
	})
	// Each unsuitable side is named, so the review sees both of a broken pair.
	joined := strings.Join(issues, "\n")
	if err != nil || !checked || len(issues) != 8 {
		t.Fatal("issues were not named one by one", issues, checked, err)
	}
	for _, want := range []string{"miss sample: fires", "hit sample: does not fire", "not registered", "disabled", "depends on a fact"} {
		if !strings.Contains(joined, want) {
			t.Fatal("missing", want, joined)
		}
	}
	if _, checked, err = VerifyCueSamples(testCtx, s.Dir, "project:unbound", "", []memory.ExperienceCue{sampledCue(grep("a"), grep("b"), "Grep")}); err != nil || checked {
		t.Fatal("an unbound project was checked", checked, err)
	}
	// Through the store: the review of this project accepts the precise cue
	// and rejects the wide one, and a plain recall admits the record at once.
	s.VerifyCueSamples = func(ctx context.Context, scope, root string, cues []memory.ExperienceCue) ([]string, bool, error) {
		return VerifyCueSamples(ctx, s.Dir, scope, root, cues)
	}
	receipt := pendingForHook(t, s, p)
	claim, _, err := s.IssueReviewClaim(testCtx, "zcode", "project:demo")
	if err != nil {
		t.Fatal(err)
	}
	recall := func(cue memory.ExperienceCue) memory.ReviewDecision {
		cue.EvidenceRefs = []string{"pending fixture"}
		return memory.ReviewDecision{EntryID: receipt.ID, Verdict: memory.ReviewRecall,
			Evidence: []memory.ReviewEvidence{{Reference: "pending fixture", Supports: "结算编码的来源"}}, NonDerivable: "各环境分别配置。", Changes: "先确认环境配置来源。", Cues: []memory.ExperienceCue{cue}}
	}
	if _, err = s.SubmitReview(testCtx, "project:demo", claim.Code, []memory.ReviewDecision{recall(sampledCue(grep("settlementCode"), grep("settlementCode invoice"), "Grep"))}); err == nil {
		t.Fatal("a wide cue was admitted")
	}
	// The decision holds the record back as a shadow: the cue's scope is what
	// the live replay has to judge, so the record only counts hits for now.
	heldBack := recall(sampledCue(grep("settlementCode"), grep("invoice"), "Grep"))
	heldBack.Shadow = true
	result, err := s.SubmitReview(testCtx, "project:demo", claim.Code, []memory.ReviewDecision{heldBack})
	if err != nil || result.Outcomes[0].RecallState != memory.RecallShadow {
		t.Fatal("a shadow decision did not hold the record back", result, err)
	}
	// The cue the review wrote is the one a live call is matched against.
	call := event("PreToolUse", p, "worker", "")
	call.Tool, call.Input = "Grep", map[string]any{"pattern": "调整 settlementCode 的读取"}
	if out := handle(t, r, call); len(out) != 0 {
		t.Fatal(out)
	}
	stats, err := s.RecallStats(testCtx, "project:demo")
	if err != nil || len(stats.Entrances) != 1 || stats.Entrances[0].Outcome != "shadow" || stats.Entrances[0].RecordID != receipt.ID {
		t.Fatal("reviewed cue did not match the live call", stats.Entrances, err)
	}
	// The second review is given the session the hit happened in and the
	// judgment the first review wrote, to read the session for it. It is
	// another claim: a record that has just become shadow waits for it.
	if err = s.ReleaseReviewClaim(testCtx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	second, _, err := s.IssueReviewClaim(testCtx, "zcode", "project:demo")
	if err != nil || second.Code == "" {
		t.Fatal("the shadow record is not offered for a second review", err)
	}
	batch, err := s.ClaimReviewBatch(testCtx, "project:demo", second.Code)
	if item := batch.Items; err != nil || len(item) != 1 || item[0].ID != receipt.ID || len(item[0].Sessions) != 1 || item[0].Sessions[0] != "worker" || item[0].Changes != "先确认环境配置来源。" {
		t.Fatal("the second review is not pointed at the hit session with its question", item, err)
	}
}

// A review window is bound by its opening message, which every host mode
// submits. A mode that approves a review window's calls without asking never
// emits the permission event, and before the opening bound the window the
// lease there could not see its work: it ran out reviewLease after every
// claim. No permission event comes anywhere in this test.
func TestReviewWindowIsBoundByItsOpeningWithoutThePermissionEvent(t *testing.T) {
	s, r, p := trialFixture(t)
	receipt := pendingForHook(t, s, p)
	body := contextText(handle(t, r, event("SessionStart", p, "main", "")))
	code := regexp.MustCompile(`[0-9a-f]{32}`).FindString(body)
	if code == "" {
		t.Fatal("reminder does not offer the review", body)
	}
	opening := fmt.Sprintf(memory.ReviewOpening, code)
	// A message that is not an opening binds nothing.
	if out := handle(t, r, event("UserPromptSubmit", p, "main", "继续手头的任务")); len(out) != 0 {
		t.Fatal(out)
	}
	if held, err := s.ReviewSessionBound(testCtx, "zcode", "project:demo", "main"); err != nil || held {
		t.Fatal("a working session was bound to the claim", held, err)
	}
	before, err := s.ActiveReviewClaim(testCtx, "project:demo")
	if err != nil || before == nil {
		t.Fatal("no claim was issued", before, err)
	}
	if out := handle(t, r, event("UserPromptSubmit", p, "window", opening)); len(out) != 0 {
		t.Fatal("the opening returned something to the window", out)
	}
	if held, err := s.ReviewSessionBound(testCtx, "zcode", "project:demo", "window"); err != nil || !held {
		t.Fatal("the window was not bound by its opening", held, err)
	}
	// The window's reads keep the claim alive: a read after a while moves the
	// lease past where the claim was issued.
	time.Sleep(1100 * time.Millisecond)
	read := event("PreToolUse", p, "window", "")
	read.Tool, read.Input = "Read", map[string]any{"file_path": "Policy.java"}
	if out := handle(t, r, read); len(out) != 0 {
		t.Fatal("a review window was stopped on a read", out)
	}
	after, err := s.ActiveReviewClaim(testCtx, "project:demo")
	if err != nil || after == nil || after.Code != code || after.LeaseUntil <= before.LeaseUntil {
		t.Fatal("the window's read did not extend the lease", before, after, err)
	}
	// The permission event, where the host emits it, still approves the work.
	batch, err := s.ClaimReviewBatch(testCtx, "project:demo", code)
	if err != nil || len(batch.Items) != 1 || batch.Items[0].ID != receipt.ID {
		t.Fatal("window did not get the batch", batch.Items, err)
	}
	cleanup := "mcp__decision-memory__memory_cleanup"
	if out := handle(t, r, permission(p, "window", cleanup, map[string]any{"action": "review_submit", "review_code": code})); out["decision"] != "approve" {
		t.Fatal("the bound window's submission was not approved", out)
	}
	// An opening that names no code opens the review for the window that
	// submitted it, when nothing else is reviewing.
	if _, err = s.SubmitReview(testCtx, "project:demo", code, []memory.ReviewDecision{{EntryID: receipt.ID, Verdict: memory.ReviewSilent, Changes: "Readable from the code in a minute."}}); err != nil {
		t.Fatal(err)
	}
	if err = s.ReleaseReviewClaim(testCtx, "project:demo", code); err != nil {
		t.Fatal(err)
	}
	second := pendingFactForHook(t, s, p, "运费按收货仓库计算。", "pending fixture: freight", "freightWarehouse")
	if second.ID == "" {
		t.Fatal("the second record was not written", second.Status, second.Notice)
	}
	if held, err := s.ReviewSessionBound(testCtx, "zcode", "project:demo", "on-demand"); err != nil || held {
		t.Fatal("a session was bound before it asked", held, err)
	}
	if out := handle(t, r, event("UserPromptSubmit", p, "on-demand", memory.ReviewDemandOpening)); len(out) != 0 {
		t.Fatal("the opening on demand returned something to the window", out)
	}
	if held, err := s.ReviewSessionBound(testCtx, "zcode", "project:demo", "on-demand"); err != nil || !held {
		t.Fatal("the window that asked on demand was not bound", held, err)
	}
	// A second window is not bound while one is reviewing.
	handle(t, r, event("UserPromptSubmit", p, "second", memory.ReviewDemandOpening))
	if held, err := s.ReviewSessionBound(testCtx, "zcode", "project:demo", "second"); err != nil || held {
		t.Fatal("a second window was bound while one is reviewing", held, err)
	}
	if batch, err = s.ClaimReviewBatch(testCtx, "project:demo", ""); err != nil || batch.Code == "" || batch.Code == code || len(batch.Items) != 1 || batch.Items[0].ID != second.ID {
		t.Fatal("the window on demand did not get the open review", batch.Code, batch.Items, err)
	}
}
