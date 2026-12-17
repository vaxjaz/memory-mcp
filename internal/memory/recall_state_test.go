package memory

import (
	"testing"

	"github.com/vaxjaz/memory-mcp/internal/matching"
)

// A new record may be read but does not wake until it is admitted.
func TestNewExperienceIsPendingAndDoesNotWake(t *testing.T) {
	s, project, in := experienceFixture(t)
	receipt, err := s.RecordExperience(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.Read(ctx, receipt.ID)
	if err != nil || stored.Entry.RecallState != RecallPending {
		t.Fatal("new record is not pending", stored.Entry.RecallState, err)
	}
	if p := receipt.TriggerPreview; p.RecordStatus != "pending" || p.EntranceCount != 2 {
		t.Fatal("receipt hides the entrances of a pending record", p)
	}
	// The admission reason travels with the record, for the review alone:
	// no search reaches it.
	if a := stored.Entry.Profile.Admission; a == nil || a.FutureDecision != in.Admission.FutureDecision || a.EvidenceRef != in.Admission.EvidenceRef {
		t.Fatal("admission reason was not stored", a)
	}
	if hits, err := s.Search(ctx, SearchInput{Scope: in.Scope, Query: "逐个核对"}); err != nil || len(hits) != 0 {
		t.Fatal("a search reached the admission reason", hits, err)
	}
	if out, err := s.LookupExperience(ctx, ExperienceLookup{Scope: in.Scope, Project: project, Task: "核对调用路径", Questions: "调用路径是否覆盖", Keywords: []string{"逐个核对"}}); err != nil || len(out.Items) != 0 {
		t.Fatal("a lookup reached the admission reason", out.Items, err)
	}
	if found, _ := s.MatchExperiences(ctx, in.Scope, "LYN 创建准入"); len(found) != 0 {
		t.Fatal("pending record woke", found)
	}
	out, err := s.LookupExperience(ctx, ExperienceLookup{Scope: in.Scope, Project: project, Task: "核对当前创建入口是否完整", Questions: "历史反例是否涉及这个入口", Keywords: []string{"LYN"}})
	if err != nil || len(out.Items) != 1 || out.Items[0].RecallStatus != "pending" || out.Items[0].RecallState != RecallPending {
		t.Fatal("pending record is not readable with its state", out.Items, err)
	}
	hits, err := s.Search(ctx, SearchInput{Scope: in.Scope, Query: "准入覆盖"})
	if err != nil || len(hits) != 1 || hits[0].RecallState != RecallPending {
		t.Fatal("search hit lacks the recall state", hits, err)
	}
	if err = s.ForceRecallState(ctx, receipt.ID, RecallApproved); err != nil {
		t.Fatal(err)
	}
	if found, _ := s.MatchExperiences(ctx, in.Scope, "LYN 创建准入"); len(found) != 1 || found[0].ID != receipt.ID {
		t.Fatal("admitted record does not wake", found)
	}
}

// Records allowed to interrupt rank ahead of pending and silent ones.
func TestLookupRanksAdmittedRecordsFirst(t *testing.T) {
	s, project, _ := factFixture(t)
	write := func(id, fact, entrance string) ExperienceReceipt {
		t.Helper()
		in := ExperienceWrite{Scope: "project:demo", Project: project, Title: "合成事实 " + id,
			Admission: &ExperienceAdmission{FutureDecision: "动这块之前先核对来源。", EvidenceRef: "fixture:" + id},
			Experience: Experience{Fact: fact,
				Evidence: []ExperienceEvidence{{Kind: "business", Reference: "fixture:" + id, Observation: "合成事实"}}}}
		if entrance != "" {
			in.Experience.Cues = []ExperienceCue{{ID: "cue_" + id, Label: id, EvidenceRefs: []string{"fixture:" + id}, Matches: []CueMatch{{Rule: matching.Rule{Op: "token"}, Entrances: []string{entrance}}}}}
		}
		return recordAdmitted(t, s, in)
	}
	approved := write("approved", "结算编码由各环境的线下系统分别配置。", "settlementApproved")
	pendingWrite := ExperienceWrite{Scope: "project:demo", Project: project, Title: "合成事实 pending",
		Admission: &ExperienceAdmission{FutureDecision: "动这块之前先核对来源。", EvidenceRef: "fixture:pending"},
		Experience: Experience{Fact: "退款审核在每天十八点之后冻结。",
			Evidence: []ExperienceEvidence{{Kind: "business", Reference: "fixture:pending", Observation: "合成事实"}}}}
	pending, err := s.RecordExperience(ctx, pendingWrite)
	if err != nil {
		t.Fatal(err)
	}
	silent := write("silent", "工单关闭之后不允许再次发起退款。", "refundClosed")
	if err := s.ForceRecallState(ctx, silent.ID, RecallSilent); err != nil {
		t.Fatal(err)
	}
	out, err := s.LookupExperience(ctx, ExperienceLookup{Scope: "project:demo", Project: project, Task: "核对三条合成事实", Questions: "哪条仍然允许提醒", Keywords: []string{"结算编码", "冻结", "工单关闭"}, Limit: 3})
	if err != nil || len(out.Items) != 3 {
		t.Fatal(len(out.Items), err)
	}
	if out.Items[0].ID != approved.ID {
		t.Fatal("admitted record is not first", out.Items[0].ID, approved.ID)
	}
	states := map[string]int{}
	for _, item := range out.Items {
		states[item.ID] = item.RecallState
	}
	if states[pending.ID] != RecallPending || states[silent.ID] != RecallSilent {
		t.Fatal("lookup lost the states", states)
	}
	if found, _ := s.MatchExperiences(ctx, "project:demo", "refundClosed"); len(found) != 0 {
		t.Fatal("silent record woke", found)
	}
}

// A shadow record is matched, so its hits can be counted, but never delivered.
func TestShadowRecordMatchesWithoutDelivering(t *testing.T) {
	s, p, in := deliveryFixture(t)
	if err := s.ForceRecallState(ctx, s.currentID(t, in), RecallShadow); err != nil {
		t.Fatal(err)
	}
	if err := s.ExperienceStartTurn(ctx, "codex", in.Scope, "shadow", "t1", "e1"); err != nil {
		t.Fatal(err)
	}
	matches, err := s.MatchExperiences(ctx, in.Scope, "WorkOrder.remark")
	if err != nil || len(matches) == 0 {
		t.Fatal("shadow record is not matched", matches, err)
	}
	c, err := s.ChallengeExperience(ctx, "codex", in.Scope, "shadow", "t1", p, matches)
	if err != nil || c.ID != "" || c.Outcome != "silent" {
		t.Fatal("shadow record was delivered", c, err)
	}
}

func (s *Store) currentID(t *testing.T, in ExperienceWrite) string {
	t.Helper()
	r, err := s.Search(ctx, SearchInput{Scope: in.Scope, Query: in.Title})
	if err != nil || len(r) != 1 {
		t.Fatal("record not found", r, err)
	}
	return r[0].ID
}

// Cues may be designed later in a recall review. A record without them is
// written, read in its structured form and still deduplicated after a rebuild.
func TestExperienceWithoutCuesIsWrittenAndDeduplicated(t *testing.T) {
	s, project, in := experienceFixture(t)
	in.Experience.Cues = nil
	receipt, err := s.RecordExperience(ctx, in)
	if err != nil {
		t.Fatal("cue-less write rejected", err)
	}
	if p := receipt.TriggerPreview; p.RecordStatus != "pending" || p.EntranceCount != 0 {
		t.Fatal("unexpected preview", p)
	}
	// Without cues the record is found through the words of its own body.
	out, err := s.LookupExperience(ctx, ExperienceLookup{Scope: in.Scope, Project: project, Task: "核对当前创建入口", Questions: "历史反例是否涉及这个入口", Keywords: []string{"准入"}})
	if err != nil || len(out.Items) != 1 || out.Items[0].Experience == nil || out.Items[0].SourceKind != "experience" {
		t.Fatal("cue-less record lost its structured form", out.Items, err)
	}
	again, err := s.RecordExperience(ctx, in)
	if err != nil || !again.Reused || again.ID != receipt.ID {
		t.Fatal("exact repeat was not reused", again.Reused, err)
	}
	// Force the derived index to be rebuilt the way an upgrade does.
	if _, err = s.db.Exec("UPDATE recall_index_version SET version=3 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	dir := s.Dir
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	var keys int
	if err = reopened.db.QueryRow("SELECT count(*) FROM experience_keys WHERE root_id=?", receipt.RootID).Scan(&keys); err != nil || keys != 1 {
		t.Fatal("rebuild dropped the duplicate key of a cue-less record", keys, err)
	}
	rebuilt, err := reopened.RecordExperience(ctx, in)
	if err != nil || !rebuilt.Reused || rebuilt.ID != receipt.ID {
		t.Fatal("duplicate root after rebuild", rebuilt.Reused, err)
	}
}

// Every new version is unverified again, including a revision of a record
// that was allowed to interrupt.
func TestRevisionOfAdmittedRecordIsPending(t *testing.T) {
	s, _, in := experienceFixture(t)
	first := recordAdmitted(t, s, in)
	in.PreviousID = first.ID
	in.Experience.Boundary = "合成修订后的边界"
	revised, err := s.RecordExperience(ctx, in)
	if err != nil || revised.ID == first.ID {
		t.Fatal("revision did not create a version", revised.ID, err)
	}
	stored, _ := s.Read(ctx, revised.ID)
	if stored.Entry.RecallState != RecallPending {
		t.Fatal("revision kept the admitted state", stored.Entry.RecallState)
	}
	if found, _ := s.MatchExperiences(ctx, in.Scope, "LYN 创建准入"); len(found) != 0 {
		t.Fatal("unverified revision woke", found)
	}
}

// An alias update keeps the version. It keeps the admitted state only when the
// match rules are the ones the review verified.
func TestAliasUpdateKeepsStateOnlyForUnchangedRules(t *testing.T) {
	s, _, in := experienceFixture(t)
	first := recordAdmitted(t, s, in)
	same := in
	same.Experience.Cues = append([]ExperienceCue(nil), in.Experience.Cues...)
	kept, err := s.RecordExperience(ctx, same)
	if err != nil || !kept.Reused || kept.ID != first.ID {
		t.Fatal("unchanged alias was not reused", kept.Reused, err)
	}
	stored, _ := s.Read(ctx, first.ID)
	if stored.Entry.RecallState != RecallApproved {
		t.Fatal("unchanged rules lost the admitted state", stored.Entry.RecallState)
	}
	changed := in
	changed.Experience.Cues = append([]ExperienceCue(nil), in.Experience.Cues...)
	changed.Experience.Cues[0].Matches = append(append([]CueMatch(nil), in.Experience.Cues[0].Matches...), CueMatch{Rule: matching.Rule{Op: "token"}, Entrances: []string{"another.admission.gate"}})
	alias, err := s.RecordExperience(ctx, changed)
	if err != nil || !alias.Reused || alias.ID != first.ID {
		t.Fatal("changed alias forked the version", alias.Reused, err)
	}
	stored, _ = s.Read(ctx, first.ID)
	if stored.Entry.RecallState != RecallPending {
		t.Fatal("new entrances kept the admitted state without a review", stored.Entry.RecallState)
	}
	if len(stored.Entry.Profile.Experience.Cues[0].Matches) != 3 {
		t.Fatal("new entrances were not stored", len(stored.Entry.Profile.Experience.Cues[0].Matches))
	}
}

// An alias update that changes the match rules withdraws a remind-only
// admission too: the widened entrances were never what the review admitted.
// An update that adds only evidence keeps the reminded state.
func TestAliasUpdateWithdrawsRemindOnlyWhenRulesChange(t *testing.T) {
	s, _, in := experienceFixture(t)
	first := recordAdmitted(t, s, in)
	if err := s.ForceRecallState(ctx, first.ID, RecallReminded); err != nil {
		t.Fatal(err)
	}
	// Alias update with a changed rule: reminded withdrawn, pending again.
	// The draft reuses the stored body word for word, so nothing but the cue
	// rules differ and the write lands through the recognition-update path.
	changed := in
	changed.RequestID = "alias-rules"
	changed.Experience.Cues = append([]ExperienceCue(nil), in.Experience.Cues...)
	changed.Experience.Cues[0].Matches = append(append([]CueMatch(nil), in.Experience.Cues[0].Matches...), CueMatch{Rule: matching.Rule{Op: "token"}, Entrances: []string{"another.admission.gate"}})
	if cueRulesKey(changed.Experience.Cues) == cueRulesKey(in.Experience.Cues) {
		t.Fatal("the alias variant did not change any cue rule")
	}
	widened, err := s.RecordExperience(ctx, changed)
	if err != nil || !widened.Reused || widened.ID != first.ID {
		t.Fatal("the rule-changing alias did not reuse the version", widened, err)
	}
	stored, _ := s.Read(ctx, first.ID)
	if stored.Entry.RecallState != RecallPending {
		t.Fatal("a rule-changing alias kept the reminded state", stored.Entry.RecallState)
	}
	// An update that adds only evidence keeps the rules, and the state with
	// them: the admission of the widened version goes back to reminded first,
	// then a supplement of only new evidence keeps that state.
	after, _ := s.Read(ctx, stored.Entry.ID)
	afterState := after.Entry.RecallState
	corroborate := in
	corroborate.RequestID = "alias-evidence"
	corroborate.PreviousID = stored.Entry.ID
	corroborate.Experience.Evidence = append([]ExperienceEvidence(nil), after.Entry.Profile.Experience.Evidence...)
	corroborate.Experience.Evidence = append(corroborate.Experience.Evidence, ExperienceEvidence{Kind: "business", Reference: "fixture:corroborate", Observation: "独立台账。"})
	corroborate.Experience.Cues = append([]ExperienceCue(nil), after.Entry.Profile.Experience.Cues...)
	if cueRulesKey(corroborate.Experience.Cues) != cueRulesKey(after.Entry.Profile.Experience.Cues) {
		t.Fatal("the supplement variant changed the cue rules")
	}
	supplemented, err := s.RecordExperience(ctx, corroborate)
	if err != nil || supplemented.Action != "revise" {
		t.Fatal("the evidence-only revision did not land", supplemented, err)
	}
	final, _ := s.Read(ctx, supplemented.ID)
	if final.Entry.RecallState != afterState {
		t.Fatal("an evidence-only revision reset the reviewed state", final.Entry.RecallState, afterState)
	}
}
