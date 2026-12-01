package memory

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/vaxjaz/memory-mcp/internal/matching"
)

var reviewFacts = []string{
	"结算编码由各环境的线下系统分别配置，代码里没有默认值。",
	"退款审核在每天十八点之后冻结，次日九点恢复。",
	"工单关闭之后不允许再次发起退款，只能新建工单。",
	"库存扣减走异步消息，超时未回执不回滚。",
	"发票红冲必须关联原蓝票，否则财务拒绝入账。",
	"灰度开关按门店维度下发，不按用户维度。",
	"对账文件在次日凌晨生成，节假日顺延。",
}

func pendingForReview(t *testing.T, s *Store, project, id, fact string) ExperienceReceipt {
	t.Helper()
	in := ExperienceWrite{Scope: "project:demo", Project: project, Title: "待审记录 " + id,
		Admission: &ExperienceAdmission{FutureDecision: "动这块之前先核对来源。", EvidenceRef: "pending:" + id},
		Experience: Experience{Fact: fact,
			Evidence: []ExperienceEvidence{{Kind: "business", Reference: "pending:" + id, Observation: "合成事实"}},
			Cues:     []ExperienceCue{{ID: "cue_" + id, Label: "入口 " + id, EvidenceRefs: []string{"pending:" + id}, Matches: []CueMatch{{Rule: matching.Rule{Op: "token", Normalize: "whitespace"}, Entrances: []string{"entrance" + id}}}}}}}
	receipt, err := s.RecordExperience(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func unverified(batch ReviewBatch) []ReviewDecision {
	out := []ReviewDecision{}
	for _, item := range batch.Items {
		out = append(out, ReviewDecision{EntryID: item.ID, Verdict: ReviewUnverified})
	}
	return out
}

// A project holds one claim at a time. Its code opens one review window, the
// window is bound by its first call, and deciding a batch pulls the next one.
func TestReviewClaimLeasesOneBatchPerProject(t *testing.T) {
	s, project, _ := experienceFixture(t)
	if claim, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo"); err != nil || claim.Code != "" || waiting != 0 {
		t.Fatal("claim without a backlog", claim.Code, waiting, err)
	}
	ids := []string{}
	for i, fact := range reviewFacts {
		ids = append(ids, pendingForReview(t, s, project, fmt.Sprint(i), fact).ID)
	}
	claim, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" || waiting != len(reviewFacts) || strings.Join(claim.EntryIDs, ",") != strings.Join(ids[:5], ",") {
		t.Fatal("first batch is not the oldest five", claim, waiting, err)
	}
	if again, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo"); err != nil || again.Code != "" || waiting != len(reviewFacts)-reviewBatchSize {
		t.Fatal("a second claim was issued while the first is held", again.Code, waiting, err)
	}
	if _, err = s.ClaimReviewBatch(ctx, "project:other", claim.Code); err == nil {
		t.Fatal("another project redeemed the code")
	}
	batch, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || len(batch.Items) != 5 || batch.Complete || batch.Procedure == "" || batch.Round != 1 {
		t.Fatal("first batch", batch.Round, len(batch.Items), err)
	}
	if batch.Items[0].ID != ids[0] || batch.Items[0].RecallStatus != "pending" || batch.Items[0].Experience == nil || len(batch.Items[0].Cues) != 1 {
		t.Fatal("item lacks what the review reads", batch.Items[0])
	}
	// The permission hook binds the window. The tool call that follows renews
	// the lease without unbinding it.
	if ok, err := s.RedeemReviewCode(ctx, "zcode", "project:demo", "review", claim.Code); err != nil || !ok {
		t.Fatal("window was not bound", err)
	}
	if ok, _ := s.RedeemReviewCode(ctx, "zcode", "project:demo", "late", claim.Code); ok {
		t.Fatal("a second window was bound to a held claim")
	}
	if _, err = s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	if bound, _ := s.ReviewSessionBound(ctx, "zcode", "project:demo", "review"); !bound {
		t.Fatal("the tool call unbound the window")
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(batch)); err != nil {
		t.Fatal(err)
	}
	next, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || len(next.Items) != 2 || next.Round != 2 || next.Complete || next.Items[0].ID != ids[5] {
		t.Fatal("decided batch did not pull the next one", next.Round, next.Items, err)
	}
	// A batch still being judged is returned as it is.
	if same, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err != nil || len(same.Items) != 2 || same.Round != 2 {
		t.Fatal("open batch was replaced", same.Round, err)
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(next)); err != nil {
		t.Fatal(err)
	}
	if last, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err != nil || !last.Complete || len(last.Items) != 0 {
		t.Fatal("review did not finish", last.Complete, last.Items, err)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	// Every record was deferred once and stays pending; a later session start
	// leases them again under a new code. An old code gives nothing while
	// another window holds the queue, and nothing once it judged everything.
	after, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || after.Code == "" || after.Code == claim.Code || waiting != len(reviewFacts) {
		t.Fatal("queue was not offered again", after.Code, waiting, err)
	}
	if ok, _ := s.RedeemReviewCode(ctx, "zcode", "project:demo", "late", claim.Code); ok {
		t.Fatal("an old code replaced a claim another window holds")
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", after.Code); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.RedeemReviewCode(ctx, "zcode", "project:demo", "late", claim.Code); ok {
		t.Fatal("a code that judged the whole queue was issued again")
	}
	// Without a code, a session that is already underway can start a review.
	ondemand, err := s.ClaimReviewBatch(ctx, "project:demo", "")
	if err != nil || ondemand.Code == "" || ondemand.Code == claim.Code || len(ondemand.Items) != 5 || ondemand.Round != 1 {
		t.Fatal("a review could not be started without a code", ondemand.Code, ondemand.Round, err)
	}
}

var windowFacts = []string{
	"结算编码按环境分别配置。", "退款审核十八点后冻结。", "工单关闭后不能再退款。", "库存扣减走异步消息。",
	"发票红冲必须关联蓝票。", "灰度开关按门店下发。", "对账文件次日凌晨生成。", "优惠券退回保留原有效期。",
	"会员等级每月一日重算。", "运费按收货仓库计算。", "预售订单不参与满减。", "赠品库存单独锁定。",
	"跨境订单需要身份证号。", "积分兑换后不可撤销。", "门店调拨要走审批流。", "价保只限七天内。",
	"电子发票开通需要税号。", "拼团未成团自动退款。", "订阅续费提前三天扣款。", "门店自提保留四十八小时。",
	"企业账户每月对账一次。", "黑名单用户不能下单。",
}

// One review window handles at most reviewWindowEntries records, whatever
// the queue holds. What is left waits for the next one.
func TestReviewWindowHandlesAtMostTwentyRecords(t *testing.T) {
	s, project, _ := experienceFixture(t)
	for i, fact := range windowFacts {
		pendingForReview(t, s, project, "w"+fmt.Sprint(i), fact)
	}
	claim, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || waiting != len(windowFacts) {
		t.Fatal(waiting, err)
	}
	decided := 0
	for round := 1; round <= reviewWindowEntries/reviewBatchSize+1; round++ {
		batch, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
		if err != nil {
			t.Fatal(err)
		}
		decided += len(batch.Items)
		if batch.Complete {
			break
		}
		if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(batch)); err != nil {
			t.Fatal(err)
		}
	}
	if decided != reviewWindowEntries {
		t.Fatal("window handled", decided, "records")
	}
	// Every record was deferred, which leaves it waiting; the window that
	// reached its limit still holds the queue until it releases.
	if _, waiting, _ = s.IssueReviewClaim(ctx, "zcode", "project:demo"); waiting != len(windowFacts) {
		t.Fatal("deferred records left the queue, or the queue was offered twice", waiting)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	// The same code opens the records the window never reached. The ones it
	// already deferred keep their place for the next code.
	if ok, err := s.RedeemReviewCode(ctx, "zcode", "project:demo", "late", claim.Code); err != nil || !ok {
		t.Fatal("an old code did not continue the review", err)
	}
	rest, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || rest.Round != 1 || rest.Complete || len(rest.Items) != len(windowFacts)-reviewWindowEntries {
		t.Fatal("the rest did not come to the old code", rest.Round, rest.Items, err)
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(rest)); err != nil {
		t.Fatal(err)
	}
	if last, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err != nil || !last.Complete {
		t.Fatal("review did not end with the last record", last, err)
	}
}

// The permission check approves a review window's work and nothing else.
func TestReviewPermissionApprovesOnlyReviewWork(t *testing.T) {
	s, project, _ := experienceFixture(t)
	pendingForReview(t, s, project, "0", reviewFacts[0])
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	approve := func(tool, memoryTool, session string, input map[string]any) bool {
		t.Helper()
		ok, err := s.ReviewPermission(ctx, "zcode", "project:demo", session, tool, memoryTool, input)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	prompt := func(text string) map[string]any { return map[string]any{"prompt": text} }
	opening := prompt(fmt.Sprintf(ReviewOpening, claim.Code))
	// Anything that does not open with 记忆复审 is left to the user. A message
	// that does, with a code this project did not issue, is a review asked
	// for on demand; TestReviewOnDemandOpensWithoutAReminder covers it.
	for _, refused := range []map[string]any{
		prompt("帮我重构这个模块"),
		prompt("领取码 " + claim.Code),
		prompt(strings.Replace(opening["prompt"].(string), "记忆复审", "代码复审", 1)),
	} {
		if approve("CreateSession", "", "main", refused) {
			t.Fatal("an unrelated window was approved", refused["prompt"])
		}
	}
	if !approve("CreateSession", "", "main", opening) {
		t.Fatal("the review window was refused")
	}
	claimCall := map[string]any{"action": "review_claim", "review_code": claim.Code}
	if approve("mcp__decision-memory__memory_cleanup", "memory_cleanup", "main", claimCall) {
		t.Fatal("the working session was allowed to do the review itself")
	}
	if !approve("mcp__decision-memory__memory_cleanup", "memory_cleanup", "review", claimCall) {
		t.Fatal("the window was not bound to its claim")
	}
	reads := []struct {
		tool, memoryTool string
		input            map[string]any
	}{
		{"mcp__decision-memory__memory_cleanup", "memory_cleanup", map[string]any{"action": "review_submit", "review_code": claim.Code}},
		{"mcp__decision-memory__memory_cleanup", "memory_cleanup", map[string]any{"action": "review_stats", "scope": "project:demo"}},
		{"mcp__decision_memory__memory_cleanup", "memory_cleanup", map[string]any{"action": "review_release", "review_code": claim.Code}},
		{"mcp__decision-memory__memory_bootstrap", "memory_bootstrap", map[string]any{}},
		{"mcp__decision-memory__memory_experience_lookup", "memory_experience_lookup", map[string]any{"scope": "project:demo"}},
		{"mcp__decision-memory__memory_search", "memory_search", map[string]any{"scope": "project:demo"}},
		{"mcp__decision-memory__memory_read", "memory_read", map[string]any{"id": "any"}},
	}
	for _, call := range reads {
		if !approve(call.tool, call.memoryTool, "review", call.input) {
			t.Fatal("review read was refused", call.tool, call.input["action"])
		}
	}
	refusals := []struct {
		tool, memoryTool, session string
		input                     map[string]any
	}{
		{"mcp__decision-memory__memory_experience_record", "memory_experience_record", "review", map[string]any{}},
		{"mcp__decision-memory__memory_reference_record", "memory_reference_record", "review", map[string]any{}},
		{"mcp__decision-memory__memory_cleanup", "memory_cleanup", "review", map[string]any{"action": "inspect", "scope": "project:demo"}},
		{"mcp__other__memory_search", "", "review", map[string]any{}},
		{"Bash", "", "review", map[string]any{"command": "rm -rf ."}},
		{"Read", "", "review", map[string]any{"file_path": "any"}},
		{"mcp__decision-memory__memory_search", "memory_search", "other", map[string]any{}},
		{"mcp__decision-memory__memory_cleanup", "memory_cleanup", "other", map[string]any{"action": "review_submit"}},
		{"CreateSession", "", "review", opening},
		{"CreateSession", "", "main", opening},
	}
	for _, call := range refusals {
		if approve(call.tool, call.memoryTool, call.session, call.input) {
			t.Fatal("approved outside the review", call.tool, call.input["action"], call.session)
		}
	}
	// An unknown code binds nobody.
	if approve("mcp__decision-memory__memory_cleanup", "memory_cleanup", "stranger", map[string]any{"action": "review_claim", "review_code": strings.Repeat("a", 32)}) {
		t.Fatal("an invented code opened a review")
	}
}

func reviewedCue(id string) []ExperienceCue {
	return []ExperienceCue{{ID: "reviewed", Label: "结算编码入口", EvidenceRefs: []string{"pending:" + id},
		Matches: []CueMatch{{Rule: matching.Rule{Op: "token", Normalize: "whitespace"}, Entrances: []string{"settlementCode"}}},
		Samples: &CueSamples{Hit: &CueSample{ToolName: "Grep", ToolInput: map[string]any{"pattern": "settlementCode"}},
			Miss: &CueSample{ToolName: "Grep", ToolInput: map[string]any{"pattern": "invoice"}}}}}
}

// A recall verdict is stored only when its cues pass the sample check. A new
// record then runs as a shadow; a second recall admits it; silent and
// unverified do what their names say.
func TestSubmitReviewGatesRecallOnSamples(t *testing.T) {
	s, project, _ := experienceFixture(t)
	first := pendingForReview(t, s, project, "0", reviewFacts[0])
	recall := ReviewDecision{EntryID: first.ID, Verdict: ReviewRecall,
		Evidence:     []ReviewEvidence{{Reference: "pending:0", Supports: "结算编码的来源", Scope: "测试环境"}},
		NonDerivable: "线下系统由各环境运维单独配置，代码里看不到。",
		Changes:      "排查结算编码问题时先确认当前环境配置来源。",
		Cues:         reviewedCue("0")}
	stored := func() int {
		var state int
		if err := s.db.QueryRow("SELECT recall_state FROM entries WHERE id=?", first.ID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	var decided int
	s.db.QueryRow("SELECT count(*) FROM review_decisions").Scan(&decided)
	if decided != 0 {
		t.Fatal("fixture stored decisions", decided)
	}
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil {
		t.Fatal(err)
	}
	// Without a verifier no recall verdict is accepted, and nothing is stored.
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, []ReviewDecision{recall}); err == nil || !strings.Contains(err.Error(), "samples cannot be checked") {
		t.Fatal("recall accepted without a sample check", err)
	}
	s.VerifyCueSamples = func(ctx context.Context, scope, root string, cues []ExperienceCue) ([]string, bool, error) {
		return []string{fmt.Sprintf("cue %q miss sample: fires the cue", cues[0].ID)}, true, nil
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, []ReviewDecision{recall}); err == nil || !strings.Contains(err.Error(), "miss sample") {
		t.Fatal("cues whose miss fires were accepted", err)
	}
	if stored() != RecallPending {
		t.Fatal("a rejected decision changed the record", stored())
	}
	s.db.QueryRow("SELECT count(*) FROM review_decisions").Scan(&decided)
	if decided != 0 {
		t.Fatal("a rejected decision was stored", decided)
	}
	s.VerifyCueSamples = func(ctx context.Context, scope, root string, cues []ExperienceCue) ([]string, bool, error) {
		return nil, true, nil
	}
	// One bad decision in a submission rejects the whole submission.
	second := pendingForReview(t, s, project, "1", reviewFacts[1])
	if err = s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	other, _, _ := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if _, err = s.SubmitReview(ctx, "project:demo", other.Code, []ReviewDecision{{EntryID: second.ID, Verdict: "perhaps"}}); err == nil {
		t.Fatal("unknown verdict accepted")
	}
	result, err := s.SubmitReview(ctx, "project:demo", other.Code, []ReviewDecision{recall,
		{EntryID: second.ID, Verdict: ReviewSilent, Changes: "可以从代码直接读出冻结时间。"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Outcomes) != 2 || result.Outcomes[0].RecallState != RecallShadow || result.Outcomes[1].RecallState != RecallSilent || result.Remaining != 0 {
		t.Fatal("unexpected outcomes", result)
	}
	saved, _ := s.Read(ctx, first.ID)
	if len(saved.Entry.Profile.Experience.Cues) != 1 || saved.Entry.Profile.Experience.Cues[0].ID != "reviewed" || saved.Entry.Profile.Experience.Cues[0].Samples == nil {
		t.Fatal("reviewed cues did not replace the record's cues", saved.Entry.Profile.Experience.Cues)
	}
	if hits, _ := s.MatchExperiences(ctx, "project:demo", "settlementCode"); len(hits) != 1 || hits[0].RecallState() != RecallShadow {
		t.Fatal("new cue does not match as shadow", hits)
	}
	// The shadow record waits for a second review; deferring leaves it as it is.
	if found, _ := s.MatchExperiences(ctx, "project:demo", "entrance1"); len(found) != 0 {
		t.Fatal("silent record still matches", found)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", other.Code); err != nil {
		t.Fatal(err)
	}
	shadow, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || shadow.Code == "" || waiting != 1 {
		t.Fatal("shadow record is not offered for a second review", waiting, err)
	}
	batch, err := s.ClaimReviewBatch(ctx, "project:demo", shadow.Code)
	if err != nil || len(batch.Items) != 1 || batch.Items[0].RecallStatus != "shadow" || len(batch.Items[0].Cues) != 1 {
		t.Fatal("shadow batch", batch.Items, err)
	}
	if result, err = s.SubmitReview(ctx, "project:demo", shadow.Code, []ReviewDecision{{EntryID: first.ID, Verdict: ReviewUnverified}}); err != nil || result.Outcomes[0].RecallState != RecallShadow {
		t.Fatal("deferral changed the shadow record", result, err)
	}
	s.ReleaseReviewClaim(ctx, "project:demo", shadow.Code)
	final, _, _ := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if result, err = s.SubmitReview(ctx, "project:demo", final.Code, []ReviewDecision{recall}); err != nil || result.Outcomes[0].RecallState != RecallApproved {
		t.Fatal("second recall did not admit the record", result, err)
	}
	if hits, _ := s.MatchExperiences(ctx, "project:demo", "settlementCode"); len(hits) != 1 || hits[0].RecallState() != RecallApproved {
		t.Fatal("admitted record does not wake", hits)
	}
	if _, waiting, _ = s.IssueReviewClaim(ctx, "zcode", "project:demo"); waiting != 0 {
		t.Fatal("admitted and silent records are still queued", waiting)
	}
	s.db.QueryRow("SELECT count(*) FROM review_decisions").Scan(&decided)
	if decided != 4 {
		t.Fatal("unexpected number of stored decisions", decided)
	}
}

// Legacy records that still interrupt come first, noisiest first. A record
// deferred twice moves behind the others that wait with it.
func TestReviewQueuePutsNoisyLegacyFirstAndDefersTwiceToTheBack(t *testing.T) {
	s, project, in := experienceFixture(t)
	ids := []string{}
	for i := 0; i < 4; i++ {
		ids = append(ids, pendingForReview(t, s, project, fmt.Sprint(i), reviewFacts[i]).ID)
	}
	deferred := func(code, id string) {
		t.Helper()
		if _, err := s.SubmitReview(ctx, "project:demo", code, []ReviewDecision{{EntryID: id, Verdict: ReviewUnverified}}); err != nil {
			t.Fatal(err)
		}
		if err := s.ReleaseReviewClaim(ctx, "project:demo", code); err != nil {
			t.Fatal(err)
		}
	}
	claim, _, _ := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	deferred(claim.Code, ids[0])
	claim, _, _ = s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if strings.Join(claim.EntryIDs, ",") != strings.Join(ids, ",") {
		t.Fatal("one deferral already moved the record", claim.EntryIDs)
	}
	deferred(claim.Code, ids[0])
	claim, _, _ = s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if strings.Join(claim.EntryIDs, ",") != strings.Join([]string{ids[1], ids[2], ids[3], ids[0]}, ",") {
		t.Fatal("twice-deferred record did not move to the back", claim.EntryIDs)
	}
	// A record written before the gate still interrupts. Once it has hits it
	// is reviewed before anything that never interrupted.
	legacy := recordAdmitted(t, s, in)
	if err := s.ForceRecallState(ctx, legacy.ID, RecallLegacy); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	claim, waiting, _ := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if waiting != 4 {
		t.Fatal("legacy record without hits joined the queue", waiting)
	}
	if err := s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	s.RecordRecallHits(ctx, []ExperienceMatch{{ID: legacy.ID}})
	claim, waiting, _ = s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err := s.RecordRecallHits(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if waiting != 5 || claim.EntryIDs[0] != legacy.ID {
		t.Fatal("noisy legacy record is not first", claim.EntryIDs, waiting)
	}
	if result, err := s.SubmitReview(ctx, "project:demo", claim.Code, []ReviewDecision{{EntryID: legacy.ID, Verdict: ReviewSilent, Changes: "规则太宽，命中都不该提醒。"}}); err != nil || result.Outcomes[0].RecallState != RecallSilent {
		t.Fatal("legacy record could not be silenced", result, err)
	}
	if found, _ := s.MatchExperiences(ctx, "project:demo", "LYN 创建准入"); len(found) != 0 {
		t.Fatal("silenced legacy record still wakes", found)
	}
}

// A session gets a fixed number of hard blocks. A compaction starts a new
// delivery context, so the same match could stop a long session once more
// after each compaction. Beyond the cap a match is named once per record as a
// hint, then nothing. Another session is not affected.
func TestHardBlocksAreCappedPerSession(t *testing.T) {
	s, p, in := deliveryFixture(t)
	matches, err := s.MatchExperiences(ctx, in.Scope, "WorkOrder.remark")
	if err != nil || len(matches) == 0 {
		t.Fatal(matches, err)
	}
	block := func(session string, compacted bool) ExperienceChallenge {
		t.Helper()
		if compacted {
			if err := s.ExperienceContextReset(ctx, "codex", in.Scope, session, experienceNonce()); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.ExperienceEnsureContext(ctx, "codex", in.Scope, session); err != nil {
			t.Fatal(err)
		}
		c, err := s.ChallengeExperience(ctx, "codex", in.Scope, session, "t1", p, matches)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for i := 0; i < HardBlockSessionCap; i++ {
		if c := block("busy", i > 0); c.Outcome != ChallengeQueryRequired {
			t.Fatalf("block %d was refused: %s", i+1, c.Outcome)
		}
	}
	if c := block("busy", true); c.Outcome != ChallengeBudgetExhausted || c.ID != "" || len(c.Matches) != 1 {
		t.Fatal("cap did not turn the block into a hint", c)
	}
	if c := block("busy", true); c.Outcome != "silent" || len(c.Matches) != 0 {
		t.Fatal("hint was repeated for the same record", c)
	}
	if c := block("fresh", false); c.Outcome != ChallengeQueryRequired {
		t.Fatal("cap leaked into another session", c.Outcome)
	}
}

func TestReviewOpeningCarriesTheCode(t *testing.T) {
	code := strings.Repeat("ab", 16)
	opening := fmt.Sprintf(ReviewOpening, code)
	if got, ok := ReviewCodeFromPrompt(opening); !ok || got != code {
		t.Fatal("code not read from the opening", got, ok)
	}
	// One line: a session that pastes the message keeps the first line.
	if strings.Contains(opening, "\n") || !strings.HasPrefix(opening, ReviewPrefix+code+" ") {
		t.Fatal("opening is not one line that opens with the code", opening)
	}
	for _, prompt := range []string{"", ReviewPrefix, ReviewPrefix + "ab", "记忆复审 " + code, strings.ToUpper(code) + " " + ReviewPrefix} {
		if got, ok := ReviewCodeFromPrompt(prompt); ok {
			t.Fatal("read a code from", prompt, got)
		}
	}
}

// A review window that keeps working keeps its claim, even when it reads code
// for longer than the lease between two memory calls. One that has done
// nothing until the lease ran out is no longer a review window.
func TestReviewWindowActivityHoldsTheLease(t *testing.T) {
	s, project, _ := experienceFixture(t)
	pendingForReview(t, s, project, "0", reviewFacts[0])
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	if ok, err := s.RedeemReviewCode(ctx, "zcode", "project:demo", "window", claim.Code); err != nil || !ok {
		t.Fatal("window was not bound", err)
	}
	setLease := func(seconds int) {
		t.Helper()
		if _, err := s.db.Exec("UPDATE review_claims SET expires=? WHERE code=?", time.Now().Add(time.Duration(seconds)*time.Second).Unix(), claim.Code); err != nil {
			t.Fatal(err)
		}
	}
	leaseLeft := func() int {
		t.Helper()
		var expires int64
		if err := s.db.QueryRow("SELECT expires FROM review_claims WHERE code=?", claim.Code).Scan(&expires); err != nil {
			t.Fatal(err)
		}
		return int(expires - time.Now().Unix())
	}
	setLease(60)
	if bound, err := s.ReviewSessionBound(ctx, "zcode", "project:demo", "window"); err != nil || !bound {
		t.Fatal("a working window lost its claim", err)
	}
	if left := leaseLeft(); left < int(reviewLease/time.Second)-30 {
		t.Fatal("the window's activity did not extend the lease", left)
	}
	setLease(-1)
	if bound, err := s.ReviewSessionBound(ctx, "zcode", "project:demo", "window"); err != nil || bound || leaseLeft() != -1 {
		t.Fatal("an idle window came back with the lease", bound, err)
	}
}
