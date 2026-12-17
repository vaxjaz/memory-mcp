package memory

import (
	"context"
	"encoding/json"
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
// record is admitted by that one verdict; only a decision that asks for the
// shadow holds it back, and a second recall admits it; silent and unverified
// do what their names say.
func TestSubmitReviewGatesRecallOnSamples(t *testing.T) {
	s, project, _ := experienceFixture(t)
	first := pendingForReview(t, s, project, "0", reviewFacts[0])
	recall := ReviewDecision{EntryID: first.ID, Verdict: ReviewRecall,
		Evidence:     []ReviewEvidence{{Reference: "pending:0", Supports: "结算编码的来源", Scope: "测试环境"}},
		NonDerivable: "线下系统由各环境运维单独配置，代码里看不到。",
		Changes:      "排查结算编码问题时先确认当前环境配置来源。",
		Cues:         reviewedCue("0")}
	heldBack := recall
	heldBack.Shadow = true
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
	result, err := s.SubmitReview(ctx, "project:demo", other.Code, []ReviewDecision{heldBack,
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
	// A shadow record with no hit since its review is NOT re-offered: nothing
	// new happened for a second review to read. Its first hit brings it back.
	quiet, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || quiet.Code != "" || waiting != 0 {
		t.Fatal("a hitless shadow record was re-offered", waiting, err)
	}
	if err = s.RecordRecallHits(ctx, []ExperienceMatch{{ID: first.ID}}); err != nil {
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
	// A deferral judged the hit it saw: without a new one the shadow is not
	// re-offered, so the queue is empty for this claim.
	if again, waiting, _ := s.IssueReviewClaim(ctx, "zcode", "project:demo"); again.Code != "" || waiting != 0 {
		t.Fatal("a deferred shadow without a new hit was re-offered", waiting)
	}
	if err = s.RecordRecallHits(ctx, []ExperienceMatch{{ID: first.ID}}); err != nil {
		t.Fatal(err)
	}
	final, _, _ := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if final.Code == "" {
		t.Fatal("no claim for the shadow after its new hit", final)
	}
	// A shadow record is admitted by a plain recall; the shadow flag is not
	// needed again, and even this second admission never starts interruptions:
	// the record becomes remind-only, not approved.
	if result, err = s.SubmitReview(ctx, "project:demo", final.Code, []ReviewDecision{recall}); err != nil || result.Outcomes[0].RecallState != RecallReminded {
		t.Fatal("second recall did not admit the record as remind-only", result, err)
	}
	if hits, _ := s.MatchExperiences(ctx, "project:demo", "settlementCode"); len(hits) != 1 || hits[0].RecallState() != RecallReminded {
		t.Fatal("admitted record does not match as reminded", hits)
	}
	if _, waiting, _ = s.IssueReviewClaim(ctx, "zcode", "project:demo"); waiting != 0 {
		t.Fatal("admitted and silent records are still queued", waiting)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", final.Code); err != nil {
		t.Fatal(err)
	}
	s.db.QueryRow("SELECT count(*) FROM review_decisions").Scan(&decided)
	if decided != 4 {
		t.Fatal("unexpected number of stored decisions", decided)
	}
	// One plain recall admits a pending record at once: it matches and never
	// interrupts. The record is written after the queue emptied, so its claim
	// is the only one waiting, and the admitted state is remind-only.
	singles := pendingForReview(t, s, project, "2", reviewFacts[2])
	if singles.ID == "" {
		t.Fatal("third pending record")
	}
	solo, _, _ := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if solo.Code == "" {
		t.Fatal("no claim for the third pending record", solo)
	}
	one := ReviewDecision{EntryID: singles.ID, Verdict: ReviewRecall,
		Evidence:     []ReviewEvidence{{Reference: "pending:2", Supports: "对账批次的来源", Scope: "测试环境"}},
		NonDerivable: "对账批次由上游系统排产，代码里看不到。",
		Changes:      "排查对账批次问题时先看上游排产。",
		Cues:         reviewedCue("2")}
	result, err = s.SubmitReview(ctx, "project:demo", solo.Code, []ReviewDecision{one})
	if err != nil || result.Outcomes[0].RecallState != RecallReminded || result.Outcomes[0].RecallStatus != "reminded" {
		t.Fatal("one recall did not admit the pending record as remind-only", result, err)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", solo.Code); err != nil {
		t.Fatal(err)
	}
	if err = s.ExperienceStartTurn(ctx, "zcode", "project:demo", "admit-once", "t1", "e1"); err != nil {
		t.Fatal(err)
	}
	matches, err := s.MatchExperiences(ctx, "project:demo", "settlementCode")
	if err != nil || len(matches) != 2 {
		t.Fatal("matches after admission", matches, err)
	}
	var fresh *ExperienceMatch
	for i := range matches {
		if matches[i].ID == singles.ID {
			fresh = &matches[i]
		}
	}
	if fresh == nil || fresh.RecallState() != RecallReminded {
		t.Fatal("the fresh admission does not match as reminded", matches)
	}
	live := []ExperienceMatch{*fresh}
	challenge, err := s.ChallengeExperience(ctx, "zcode", "project:demo", "admit-once", "t1", project, live)
	if err != nil || challenge.ID != "" || challenge.Outcome != "reminded" || challenge.Context == "" {
		t.Fatal("a fresh admission did not shunt to a reminder", challenge, err)
	}
	if !strings.Contains(challenge.Context, reviewFacts[2]) {
		t.Fatal("the reminder does not quote the admitted fact", challenge.Context)
	}
	// The reminder is non-blocking: no query_required, no challenge ID, and the
	// same call stays silent afterwards.
	if again, err := s.ChallengeExperience(ctx, "zcode", "project:demo", "admit-once", "t1", project, live); err != nil || again.Outcome != "silent" {
		t.Fatal("the first-admission reminder repeated", again, err)
	}
}

// A resubmission of a decision this claim already stored is idempotent: the
// same verdict replays the outcome it produced, stores nothing new and never
// turns a shadow into an admitted record on its own. A different verdict for
// the same record under the same code is a conflict and is refused whole.
func TestSubmitReviewSameDecisionRetryIsIdempotent(t *testing.T) {
	s, project, _ := experienceFixture(t)
	record := pendingForReview(t, s, project, "0", reviewFacts[0])
	s.VerifyCueSamples = func(ctx context.Context, scope, root string, cues []ExperienceCue) ([]string, bool, error) {
		return nil, true, nil
	}
	holdBack := ReviewDecision{EntryID: record.ID, Verdict: ReviewRecall, Shadow: true,
		Evidence:     []ReviewEvidence{{Reference: "pending:0", Supports: "结算编码的来源", Scope: "测试环境"}},
		NonDerivable: "线下系统由各环境运维单独配置，代码里看不到。",
		Changes:      "排查结算编码问题时先确认当前环境配置来源。",
		Cues:         reviewedCue("0")}
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	first, err := s.SubmitReview(ctx, "project:demo", claim.Code, []ReviewDecision{holdBack})
	if err != nil || first.Outcomes[0].RecallState != RecallShadow {
		t.Fatal("the shadow request did not hold the record back", first, err)
	}
	// Same verdict, same code: the stored outcome replays; no new row, no
	// silent promotion of the shadow record.
	retry, err := s.SubmitReview(ctx, "project:demo", claim.Code, []ReviewDecision{holdBack})
	if err != nil || len(retry.Outcomes) != 1 || retry.Outcomes[0].RecallState != RecallShadow {
		t.Fatal("a same-verdict retry did not replay the shadow outcome", retry, err)
	}
	if n := decidedBy(t, s, record.ID, claim.Code); n != 1 {
		t.Fatal("a retry stored a second decision row", n)
	}
	// A different verdict for the same record under the same code is refused,
	// and nothing of the submission lands.
	conflict := holdBack
	conflict.Verdict = ReviewSilent
	conflict.Shadow = false
	conflict.Changes = "可以从代码直接读出。"
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, []ReviewDecision{conflict}); err == nil || !strings.Contains(err.Error(), "was decided recall") {
		t.Fatal("a conflicting verdict overwrote the first decision", err)
	}
	var state int
	if err = s.db.QueryRow("SELECT recall_state FROM entries WHERE id=?", record.ID).Scan(&state); err != nil || state != RecallShadow {
		t.Fatal("a conflicting retry changed the record", state, err)
	}
	if n := decidedBy(t, s, record.ID, claim.Code); n != 1 {
		t.Fatal("a conflicting retry stored a decision", n)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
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

// expireClaim moves a claim's lease into the past, as a window that did
// nothing for reviewLease leaves it.
func expireClaim(t *testing.T, s *Store, code string) {
	t.Helper()
	if _, err := s.db.Exec("UPDATE review_claims SET expires=? WHERE code=?", time.Now().Add(-time.Second).Unix(), code); err != nil {
		t.Fatal(err)
	}
}

func claimState(t *testing.T, s *Store, code string) string {
	t.Helper()
	var state string
	if err := s.db.QueryRow("SELECT state FROM review_claims WHERE code=?", code).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func decidedBy(t *testing.T, s *Store, entry, code string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM review_decisions WHERE entry_id=? AND claim_code=?", entry, code).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func itemIDs(batch ReviewBatch) []string {
	ids := []string{}
	for _, item := range batch.Items {
		ids = append(ids, item.ID)
	}
	return ids
}

// silent keeps every record of a batch readable without interrupting, which
// takes the records out of the queue for the next code as well.
func silent(batch ReviewBatch) []ReviewDecision {
	out := []ReviewDecision{}
	for _, item := range batch.Items {
		out = append(out, ReviewDecision{EntryID: item.ID, Verdict: ReviewSilent, Changes: "Readable from the code in a minute."})
	}
	return out
}

// A review window is bound by its opening message, not only by the permission
// event: a host mode that approves a review window's calls without asking
// never emits that event, and there the lease could not see the window's
// work. The tool call that follows keeps the binding, and a second window
// does not take the claim.
func TestReviewOpeningBindsTheWindowWithoutAPermissionEvent(t *testing.T) {
	s, project, _ := experienceFixture(t)
	pendingForReview(t, s, project, "0", reviewFacts[0])
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	if bound, refusal, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "window", "帮我重构这个模块"); err != nil || bound || refusal != "" {
		t.Fatal("a message that is not a review opening bound a session", bound, refusal, err)
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "window", fmt.Sprintf(ReviewOpening, claim.Code)); err != nil || !bound {
		t.Fatal("the opening did not bind the window", bound, err)
	}
	if held, _ := s.ReviewSessionBound(ctx, "zcode", "project:demo", "window"); !held {
		t.Fatal("the bound session is not a review window")
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "second", fmt.Sprintf(ReviewOpening, claim.Code)); err != nil || bound {
		t.Fatal("a second window took a held claim", bound, err)
	}
	batch, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || len(batch.Items) != 1 {
		t.Fatal("the bound window did not get the batch", batch.Items, err)
	}
	if held, _ := s.ReviewSessionBound(ctx, "zcode", "project:demo", "window"); !held {
		t.Fatal("the tool call unbound the window")
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(batch)); err != nil {
		t.Fatal(err)
	}
}

// An opening that names no code asks for the review on demand, and the window
// that submits it is the one bound: to a claim a session start issued and
// nobody used, or to a new one. Another window's review, or an empty queue,
// opens nothing.
func TestReviewOpeningWithoutACodeOpensTheReviewForThatWindow(t *testing.T) {
	s, project, _ := experienceFixture(t)
	id := pendingForReview(t, s, project, "0", reviewFacts[0]).ID
	if bound, refusal, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "window", ReviewDemandOpening); err != nil || !bound {
		t.Fatal("the opening without a code bound nothing", bound, refusal, err)
	}
	batch, err := s.ClaimReviewBatch(ctx, "project:demo", "")
	if err != nil || batch.Code == "" || strings.Join(itemIDs(batch), ",") != id {
		t.Fatal("the window did not get the waiting record", batch.Code, batch.Items, err)
	}
	if held, _ := s.ReviewSessionBound(ctx, "zcode", "project:demo", "window"); !held {
		t.Fatal("the window that asked on demand is not bound")
	}
	if bound, refusal, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "second", ReviewDemandOpening); err != nil || bound || !strings.Contains(refusal, "another review window") {
		t.Fatal("a second window was bound while one is reviewing", bound, refusal, err)
	}
	// A reminder nobody used is the window's claim when it opens on demand.
	if err = s.ReleaseReviewClaim(ctx, "project:demo", batch.Code); err != nil {
		t.Fatal(err)
	}
	issued, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || issued.Code == "" {
		t.Fatal(issued.Code, err)
	}
	if bound, _, er := s.BindReviewWindow(ctx, "zcode", "project:demo", "third", ReviewDemandOpening); er != nil || !bound {
		t.Fatal("the opening did not take the claim nobody used", bound, er)
	}
	active, err := s.ActiveReviewClaim(ctx, "project:demo")
	if err != nil || active == nil || active.Code != issued.Code {
		t.Fatal("the window was not bound to the issued claim", active, err)
	}
	// Nothing waiting: an opening on demand opens nothing.
	if _, err = s.SubmitReview(ctx, "project:demo", issued.Code, []ReviewDecision{{EntryID: id, Verdict: ReviewSilent, Changes: "Readable from the code in a minute."}}); err != nil {
		t.Fatal(err)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", issued.Code); err != nil {
		t.Fatal(err)
	}
	if bound, refusal, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "fourth", ReviewDemandOpening); err != nil || bound || !strings.Contains(refusal, "nothing is waiting") {
		t.Fatal("a review was opened with nothing to do", bound, refusal, err)
	}
}

// lateFacts are twelve records that share no wording, so the write comparison
// keeps them twelve.
var lateFacts = []string{
	"结算编码由各环境的线下系统分别配置，代码里没有默认值。",
	"退款审核在每天十八点之后冻结，次日九点恢复。",
	"工单关闭之后不允许再次发起退款，只能新建工单。",
	"库存扣减走异步消息，超时未回执不回滚。",
	"发票红冲必须关联原蓝票，否则财务拒绝入账。",
	"灰度开关按门店维度下发，不按用户维度。",
	"对账文件在次日凌晨生成，节假日顺延。",
	"优惠券退回后保留原有效期。",
	"会员等级每月一日重算。",
	"运费按收货仓库计算。",
	"预售订单不参与满减。",
	"跨境订单需要身份证号。",
}

// A window may wait longer than the lease, for an approval or for its model.
// Its records went back to the queue; when no other review took them, the
// submission is still stored and the claim is taken up again under its code.
// A claim a session start issued and nobody took does not count as taken. A
// review another window is doing does, and so does a record it decided.
func TestLateSubmissionIsAcceptedWhenNoOtherReviewTookTheBatch(t *testing.T) {
	s, project, _ := experienceFixture(t)
	ids := []string{}
	for i, fact := range lateFacts {
		ids = append(ids, pendingForReview(t, s, project, fmt.Sprint(i), fact).ID)
	}
	if len(ids) != len(lateFacts) {
		t.Fatal("the fixture did not write twelve records", len(ids))
	}
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "window", fmt.Sprintf(ReviewOpening, claim.Code)); err != nil || !bound {
		t.Fatal("the window was not bound", bound, err)
	}
	batch, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || strings.Join(itemIDs(batch), ",") != strings.Join(ids[:5], ",") {
		t.Fatal("first batch", itemIDs(batch), err)
	}
	// The lease ran out while the window worked. Nobody else came: stored.
	expireClaim(t, s, claim.Code)
	result, err := s.SubmitReview(ctx, "project:demo", claim.Code, silent(batch))
	if err != nil || len(result.Outcomes) != 5 || !strings.Contains(result.Notice, "ran out") || !strings.Contains(result.Notice, "accepted") {
		t.Fatal("a late submission was not accepted on a free queue", result, err)
	}
	if active, err := s.ActiveReviewClaim(ctx, "project:demo"); err != nil || active == nil || active.Code != claim.Code {
		t.Fatal("the claim was not taken up again", active, err)
	}
	next, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || strings.Join(itemIDs(next), ",") != strings.Join(ids[5:10], ",") || next.Round != 2 {
		t.Fatal("the review did not go on", itemIDs(next), next.Round, err)
	}
	// A session start came meanwhile and leased the records for a reminder
	// nobody used. That claim gives way.
	expireClaim(t, s, claim.Code)
	reminder, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || reminder.Code == "" || waiting == 0 {
		t.Fatal("the session start did not lease the free queue", reminder.Code, waiting, err)
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, silent(next)); err != nil {
		t.Fatal("an unused reminder blocked a late submission", err)
	}
	if state := claimState(t, s, reminder.Code); state != reviewReleased {
		t.Fatal("the unused reminder still holds records", state)
	}
	// Another window is reviewing: its review stands, the late one is refused.
	last, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || strings.Join(itemIDs(last), ",") != strings.Join(ids[10:], ",") {
		t.Fatal("last batch", itemIDs(last), err)
	}
	expireClaim(t, s, claim.Code)
	other, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || other.Code == "" {
		t.Fatal(other.Code, err)
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "other", fmt.Sprintf(ReviewOpening, other.Code)); err != nil || !bound {
		t.Fatal("the other window was not bound", bound, err)
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(last)); err == nil || !strings.Contains(err.Error(), "another review window holds") {
		t.Fatal("a late submission was not refused while another window reviews", err)
	}
	// The other window decided one record and stopped. That record is its
	// verdict's; the rest is still accepted, once the submission leaves it out.
	otherBatch, err := s.ClaimReviewBatch(ctx, "project:demo", other.Code)
	if err != nil || strings.Join(itemIDs(otherBatch), ",") != strings.Join(ids[10:], ",") {
		t.Fatal("the other window did not get the free records", itemIDs(otherBatch), err)
	}
	if _, err = s.SubmitReview(ctx, "project:demo", other.Code, unverified(otherBatch)[:1]); err != nil {
		t.Fatal(err)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", other.Code); err != nil {
		t.Fatal(err)
	}
	_, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(last))
	if err == nil || !strings.Contains(err.Error(), "another review") || !strings.Contains(err.Error(), ids[10]) {
		t.Fatal("a record another review decided was not named", err)
	}
	if n := decidedBy(t, s, ids[11], claim.Code); n != 0 {
		t.Fatal("a rejected late submission stored a decision", n)
	}
	result, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(last)[1:])
	if err != nil || len(result.Outcomes) != 1 {
		t.Fatal("the rest of the late submission was not accepted", result, err)
	}
	if n := decidedBy(t, s, ids[10], other.Code); n != 1 {
		t.Fatal("the other review's verdict was not kept", n)
	}
}

// A code claimed again after its lease ran out resumes the batch its window
// was working on, and the window stays bound. A claim a session start issued
// and nobody took gives way; a review another window is doing does not.
func TestReclaimAfterTheLeaseKeepsTheBatchInProgress(t *testing.T) {
	s, project, _ := experienceFixture(t)
	ids := []string{}
	for i, fact := range reviewFacts {
		ids = append(ids, pendingForReview(t, s, project, fmt.Sprint(i), fact).ID)
	}
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "window", fmt.Sprintf(ReviewOpening, claim.Code)); err != nil || !bound {
		t.Fatal("the window was not bound", bound, err)
	}
	if first, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err != nil || strings.Join(itemIDs(first), ",") != strings.Join(ids[:5], ",") {
		t.Fatal("first batch", itemIDs(first), err)
	}
	expireClaim(t, s, claim.Code)
	again, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || strings.Join(itemIDs(again), ",") != strings.Join(ids[:5], ",") || again.Round != 1 {
		t.Fatal("the batch in progress was not resumed", itemIDs(again), again.Round, err)
	}
	if held, _ := s.ReviewSessionBound(ctx, "zcode", "project:demo", "window"); !held {
		t.Fatal("the window lost its claim across the resume")
	}
	// A reminder nobody used gives way.
	expireClaim(t, s, claim.Code)
	reminder, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || reminder.Code == "" {
		t.Fatal(reminder.Code, err)
	}
	if _, err = s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal("an unused reminder blocked the resume", err)
	}
	if state := claimState(t, s, reminder.Code); state != reviewReleased {
		t.Fatal("the unused reminder still holds records", state)
	}
	// A review another window is doing does not.
	expireClaim(t, s, claim.Code)
	other, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || other.Code == "" {
		t.Fatal(other.Code, err)
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "other", fmt.Sprintf(ReviewOpening, other.Code)); err != nil || !bound {
		t.Fatal("the other window was not bound", bound, err)
	}
	if _, err = s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err == nil || !strings.Contains(err.Error(), "another review window holds") {
		t.Fatal("an old code replaced a review another window is doing", err)
	}
}

// A code with nothing left to review is not issued again, and leaves the
// claim a session start issued alone.
func TestAnExhaustedCodeTouchesNoOtherClaim(t *testing.T) {
	s, project, _ := experienceFixture(t)
	pendingForReview(t, s, project, "0", reviewFacts[0])
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	batch, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, unverified(batch)); err != nil {
		t.Fatal(err)
	}
	if err = s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	// The record was deferred and waits again; a session start leases it.
	reminder, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || reminder.Code == "" || waiting != 1 {
		t.Fatal("the deferred record was not offered again", reminder.Code, waiting, err)
	}
	if _, err = s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err == nil || !strings.Contains(err.Error(), "nothing is left") || !strings.Contains(err.Error(), "was released") {
		t.Fatal("an exhausted code was issued again", err)
	}
	if state := claimState(t, s, reminder.Code); state != reviewIssued {
		t.Fatal("the exhausted code moved another claim", state)
	}
}

// A refusal names its cause: a code this project did not issue, also when it
// was retyped short or in the wrong case, and a claim another window holds.
func TestReviewRefusalsNameTheCause(t *testing.T) {
	s, project, _ := experienceFixture(t)
	pendingForReview(t, s, project, "0", reviewFacts[0])
	if _, err := s.ClaimReviewBatch(ctx, "project:demo", strings.Repeat("a", 32)); err == nil || !strings.Contains(err.Error(), "is not one this project issued") {
		t.Fatal("an unknown code was not named", err)
	}
	if _, err := s.ClaimReviewBatch(ctx, "project:demo", strings.Repeat("a", 31)); err == nil || !strings.Contains(err.Error(), "31 characters") {
		t.Fatal("a code retyped short was not named", err)
	}
	upper := strings.ToUpper(strings.Repeat("ab", 16))
	if _, err := s.SubmitReview(ctx, "project:demo", upper, []ReviewDecision{{EntryID: "any", Verdict: ReviewUnverified}}); err == nil || !strings.Contains(err.Error(), "0-9 and a-f") {
		t.Fatal("an uppercase code was not named", err)
	}
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "window", fmt.Sprintf(ReviewOpening, claim.Code)); err != nil || !bound {
		t.Fatal("the window was not bound", bound, err)
	}
	if bound, refusal, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "second", fmt.Sprintf(ReviewOpening, claim.Code)); err != nil || bound || !strings.Contains(refusal, "held by another review window until") {
		t.Fatal("a held claim was not named", bound, refusal, err)
	}
}

// Every code the service issues has 32 digits, so a 31-digit code is a copy
// that lost one. The refusal says that of the code sent, and when one claim
// of the project is one character from what was sent it names that claim on
// every review action. A review window once read the old refusal as a
// 31-digit claim of the service, called the review deadlocked and told the
// user to wait for the lease to run out.
func TestRefusalNamesTheClaimARetypedCodeIsOneCharacterFrom(t *testing.T) {
	s, project, _ := experienceFixture(t)
	pendingForReview(t, s, project, "0", reviewFacts[0])
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || len(claim.Code) != 32 {
		t.Fatal(claim.Code, err)
	}
	flip := func(digit byte) string {
		if digit == '0' {
			return "1"
		}
		return "0"
	}
	dropped := claim.Code[:11] + claim.Code[12:]
	replaced := claim.Code[:5] + flip(claim.Code[5]) + claim.Code[6:]
	inserted := claim.Code + "0"
	two := flip(claim.Code[0]) + flip(claim.Code[1]) + claim.Code[2:]
	named := "one character: " + claim.Code + ". Copy that code exactly"
	actions := map[string]func(string) error{
		"review_claim": func(code string) error { _, err := s.ClaimReviewBatch(ctx, "project:demo", code); return err },
		"review_submit": func(code string) error {
			_, err := s.SubmitReview(ctx, "project:demo", code, []ReviewDecision{{EntryID: "any", Verdict: ReviewUnverified}})
			return err
		},
		"review_release": func(code string) error { return s.ReleaseReviewClaim(ctx, "project:demo", code) },
	}
	for action, call := range actions {
		for shape, code := range map[string]string{"dropped": dropped, "replaced": replaced, "inserted": inserted} {
			err := call(code)
			if err == nil || !strings.Contains(err.Error(), "is not one this project issued") || !strings.Contains(err.Error(), named) {
				t.Fatalf("%s: a digit %s did not name the claim: %v", action, shape, err)
			}
		}
		if err := call(two); err == nil || strings.Contains(err.Error(), "one character") {
			t.Fatalf("%s: a code two characters from the claim was matched to it: %v", action, err)
		}
	}
	if err := actions["review_claim"](dropped); err == nil || !strings.Contains(err.Error(), "the code sent has 31 characters, so a digit is missing") {
		t.Fatal("the short code sent was not named as such", err)
	}
	if near, err := nearReviewCode(ctx, s.db, "project:other", dropped); err != nil || near != "" {
		t.Fatal("another project was shown the claim", near, err)
	}
	for _, pair := range [][2]string{{"abc", "abxc"}, {"abxc", "abc"}, {"abc", "abd"}, {"a", ""}, {"", "a"}, {"abc", "ab"}} {
		if !oneCharacterApart(pair[0], pair[1]) || !oneCharacterApart(pair[1], pair[0]) {
			t.Fatal("not one character apart:", pair)
		}
	}
	for _, pair := range [][2]string{{"abc", "abc"}, {"abc", "xyz"}, {"abc", "abxy"}, {"abc", "abxd"}, {"", ""}} {
		if oneCharacterApart(pair[0], pair[1]) {
			t.Fatal("called one character apart:", pair)
		}
	}
	// The refusals moved nothing: the right code still claims the batch.
	if batch, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code); err != nil || batch.Code != claim.Code {
		t.Fatal("the claim did not survive the refusals", batch.Code, err)
	}
}

// A window whose lease ran out may still hand in its work: the permission
// check approves its review actions and its reads, and the tool says whether
// the submission was accepted. Nothing outside the review is approved, and a
// claim another window holds is never handed out on the service's word.
func TestReviewPermissionKeepsTheWindowAfterItsLeaseRanOut(t *testing.T) {
	s, project, _ := experienceFixture(t)
	pendingForReview(t, s, project, "0", reviewFacts[0])
	pendingForReview(t, s, project, "1", reviewFacts[1])
	claim, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || claim.Code == "" {
		t.Fatal(claim.Code, err)
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "window", fmt.Sprintf(ReviewOpening, claim.Code)); err != nil || !bound {
		t.Fatal("the window was not bound", bound, err)
	}
	approve := func(tool, memoryTool, session string, input map[string]any) bool {
		t.Helper()
		ok, err := s.ReviewPermission(ctx, "zcode", "project:demo", session, tool, memoryTool, input)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	cleanup := "mcp__decision-memory__memory_cleanup"
	// A bound window keeps claiming with any code; the tool reports one that is wrong.
	if !approve(cleanup, "memory_cleanup", "window", map[string]any{"action": "review_claim", "review_code": strings.Repeat("a", 32)}) {
		t.Fatal("a bound window was stopped from claiming")
	}
	expireClaim(t, s, claim.Code)
	if held, _ := s.ReviewSessionBound(ctx, "zcode", "project:demo", "window"); held {
		t.Fatal("a window whose lease ran out is still held")
	}
	review := []struct {
		tool, memoryTool string
		input            map[string]any
	}{
		{cleanup, "memory_cleanup", map[string]any{"action": "review_submit", "review_code": claim.Code}},
		{cleanup, "memory_cleanup", map[string]any{"action": "review_release", "review_code": claim.Code}},
		{cleanup, "memory_cleanup", map[string]any{"action": "review_stats", "scope": "project:demo"}},
		{"mcp__decision-memory__memory_search", "memory_search", map[string]any{"scope": "project:demo"}},
	}
	for _, call := range review {
		if !approve(call.tool, call.memoryTool, "window", call.input) {
			t.Fatal("a window whose lease ran out was stopped from its review work", call.input["action"])
		}
	}
	outside := []struct {
		tool, memoryTool string
		input            map[string]any
	}{
		{"Bash", "", map[string]any{"command": "ls"}},
		{"mcp__decision-memory__memory_experience_record", "memory_experience_record", map[string]any{}},
		{cleanup, "memory_cleanup", map[string]any{"action": "inspect", "scope": "project:demo"}},
	}
	for _, call := range outside {
		if approve(call.tool, call.memoryTool, "window", call.input) {
			t.Fatal("approved outside the review", call.tool, call.input["action"])
		}
		if approve(call.tool, call.memoryTool, "stranger", call.input) {
			t.Fatal("approved a session that never held a claim", call.tool, call.input["action"])
		}
	}
	if approve(cleanup, "memory_cleanup", "stranger", review[0].input) {
		t.Fatal("a session that never held a claim was allowed to submit")
	}
	// A claim another window holds is not handed out on the service's word.
	other, _, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || other.Code == "" {
		t.Fatal(other.Code, err)
	}
	if bound, _, err := s.BindReviewWindow(ctx, "zcode", "project:demo", "other-window", fmt.Sprintf(ReviewOpening, other.Code)); err != nil || !bound {
		t.Fatal("the other window was not bound", bound, err)
	}
	heldCall := map[string]any{"action": "review_claim", "review_code": other.Code}
	for _, session := range []string{"stranger", "window"} {
		if approve(cleanup, "memory_cleanup", session, heldCall) {
			t.Fatal("a held claim was handed out to", session)
		}
	}
	if !approve(cleanup, "memory_cleanup", "other-window", heldCall) {
		t.Fatal("the window holding the claim was stopped from claiming")
	}
}

// A second review is pointed at the sessions a record hit in: the newest
// first and at most reviewHitSessions, without a replay that has no session
// or a row of another record. It also gets the judgment the first review
// wrote when it moved the record to shadow, found by the record's root, and
// not a later decision that admitted it.
func TestReviewItemNamesHitSessionsAndTheJudgment(t *testing.T) {
	s, _, in := deliveryFixture(t)
	id := s.currentID(t, in)
	read, err := s.Read(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	logged := func(session, detail string) {
		t.Helper()
		if err := s.HookLog(ctx, "PreToolUse", in.Scope, session, "experience_probe", detail); err != nil {
			t.Fatal(err)
		}
	}
	hit := `{"tool":"Grep","candidate_ids":[{"id":"` + id + `","cue_id":"remark"}],"outcome":"shadow"}`
	logged("oldest", hit)
	logged("", hit)
	logged("bystander", `{"tool":"Grep","candidate_ids":[{"id":"another-record","cue_id":"x"}],"outcome":"shadow"}`)
	logged("third", hit)
	for _, session := range []string{"first", "second", "fifth", "fourth"} {
		logged(session, hit)
	}
	sessions, err := reviewItemSessions(ctx, s.db, in.Scope, id)
	want := []string{"fourth", "fifth", "second", "first", "third"}
	if err != nil || strings.Join(sessions, ",") != strings.Join(want, ",") {
		t.Fatal("hit sessions are not the newest first within the bound", sessions, err)
	}
	if sessions, err = reviewItemSessions(ctx, s.db, "project:other", id); err != nil || sessions == nil || len(sessions) != 0 {
		t.Fatal("a record without hits should give an empty list", sessions, err)
	}
	decided := func(verdict string, state int, changes string) {
		t.Helper()
		raw, _ := json.Marshal(ReviewDecision{EntryID: id, Verdict: verdict, Changes: changes})
		if _, err := s.db.Exec("INSERT INTO review_decisions(scope,entry_id,claim_code,verdict,decision_json,recall_state,created_at)VALUES(?,?,?,?,?,?,?)", in.Scope, id, "code", verdict, string(raw), state, "2026-11-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	decided(ReviewUnverified, RecallPending, "")
	decided(ReviewRecall, RecallShadow, "先确认环境配置来源。")
	decided(ReviewRecall, RecallApproved, "放行。")
	if changes, err := reviewItemChanges(ctx, s.db, read.Entry.RootID); err != nil || changes != "先确认环境配置来源。" {
		t.Fatal("the judgment that moved the record to shadow was not found", changes, err)
	}
	if changes, err := reviewItemChanges(ctx, s.db, "root-without-decisions"); err != nil || changes != "" {
		t.Fatal("a record no review moved should carry no judgment", changes, err)
	}
	// The counter and the log are not the same thing. Hits counted without a
	// log row are named, so a review does not take an empty list for a record
	// that never matched; the seven logged calls here are six sessions.
	if err := s.ForceRecallState(ctx, id, RecallShadow); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE entries SET recall_hits=10 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	claim, _, err := s.IssueReviewClaim(ctx, "codex", in.Scope)
	if err != nil || claim.Code == "" {
		t.Fatal("the shadow record was not offered", err)
	}
	batch, err := s.ClaimReviewBatch(ctx, in.Scope, claim.Code)
	if item := batch.Items; err != nil || len(item) != 1 || item[0].ID != id || item[0].HitsWithoutDetail != 3 || len(item[0].Sessions) != reviewHitSessions {
		t.Fatal("hits without a logged call were not named", item, err)
	}
	if _, err = s.db.Exec("UPDATE entries SET recall_hits=2 WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if batch, err = s.ClaimReviewBatch(ctx, in.Scope, claim.Code); err != nil || batch.Items[0].HitsWithoutDetail != 0 {
		t.Fatal("more logged calls than counted hits must not give a negative count", batch.Items, err)
	}
}

// A retried tool call keeps its tool-use ID: its matches are counted once, and
// a record that first matched on the retry still gets its one hit. A call the
// host could not identify is counted as it happens, the way it always was.
func TestRecallHitsAreCountedOncePerCall(t *testing.T) {
	s, project, in := experienceFixture(t)
	record := pendingForReview(t, s, project, "0", reviewFacts[0])
	matches := []ExperienceMatch{{ID: record.ID}}
	if err := s.RecordRecallHitsForCall(ctx, "call-1", matches); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRecallHitsForCall(ctx, "call-1", matches); err != nil {
		t.Fatal(err)
	}
	// A retry can also broaden what the call matched.
	if err := s.RecordRecallHitsForCall(ctx, "call-1", matches); err != nil {
		t.Fatal(err)
	}
	stored, err := s.Read(ctx, record.ID)
	if err != nil || stored.Entry.RecallHits != 1 {
		t.Fatal("a retried call was counted more than once", stored.Entry.RecallHits, err)
	}
	// Another call is another observation.
	if err := s.RecordRecallHitsForCall(ctx, "call-2", matches); err != nil {
		t.Fatal(err)
	}
	stored, err = s.Read(ctx, record.ID)
	if err != nil || stored.Entry.RecallHits != 2 {
		t.Fatal("a second call was not counted", stored.Entry.RecallHits, err)
	}
	// The unshadowed record still counts on every call.
	other := in
	other.RequestID = "counting-plain"
	plain := seedExperience(t, s, other)
	if err := s.RecordRecallHits(ctx, []ExperienceMatch{{ID: plain.ID}}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRecallHits(ctx, []ExperienceMatch{{ID: plain.ID}}); err != nil {
		t.Fatal(err)
	}
	stored, err = s.Read(ctx, plain.ID)
	if err != nil || stored.Entry.RecallHits != 2 {
		t.Fatal("the unnamed path changed", stored.Entry.RecallHits, err)
	}
	// An over-long call ID falls back to the unnamed path instead of failing.
	if err := s.RecordRecallHitsForCall(ctx, strings.Repeat("x", 513), matches); err != nil {
		t.Fatal(err)
	}
}
