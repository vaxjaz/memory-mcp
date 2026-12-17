package memory

import (
	"testing"
)

// A library keeps what happened before the recall counter existed: every
// challenge, and the newest probe events. The first open by a program with
// the counter folds that history into recall_hits, once, so the records that
// interrupted most before an upgrade are the first a review sees.
func TestRecallHitsStartFromStoredHistory(t *testing.T) {
	s, p, in := deliveryFixture(t)
	id := s.currentID(t, in)
	matches, err := s.MatchExperiences(ctx, in.Scope, "WorkOrder.remark")
	if err != nil || len(matches) == 0 {
		t.Fatal(matches, err)
	}
	// Three interruptions and two quiet matches, the way older programs left them.
	for i := 0; i < 3; i++ {
		if err := s.ExperienceContextReset(ctx, "codex", in.Scope, "old", experienceNonce()); err != nil {
			t.Fatal(err)
		}
		if c, err := s.ChallengeExperience(ctx, "codex", in.Scope, "old", "t1", p, matches); err != nil || c.ID == "" {
			t.Fatal("challenge was not created", c.ID, err)
		}
	}
	logged := func(result, detail string) {
		t.Helper()
		if err := s.HookLog(ctx, "PreToolUse", in.Scope, "old", result, detail); err != nil {
			t.Fatal(err)
		}
	}
	hit := func(cue, record string) string {
		return `{"tool":"Grep","candidate_ids":[{"id":"` + record + `","cue_id":"` + cue + `"}]`
	}
	logged("experience_probe", hit("remark", id)+`,"outcome":"silent"}`)
	logged("experience_probe", hit("log_input", id)+`,"outcome":"silent"}`)
	// An older program may have kept the candidate as a bare string; it counts too.
	logged("experience_probe", `{"candidate_ids":["`+id+`"]}`)
	// None of these may count: the event of a challenge (the challenge already
	// does), another result, damaged text, and a record that no longer exists.
	logged("experience_probe", hit("remark", id)+`,"outcome":"query_required","challenge_id":"`+experienceNonce()+`"}`)
	logged("lookup_call_bound", id)
	logged("experience_probe", "not json at all")
	logged("experience_probe", hit("x", "forgotten-record")+`}`)

	legacy := func(record string) {
		t.Helper()
		if err := s.ForceRecallState(ctx, record, RecallLegacy); err != nil {
			t.Fatal(err)
		}
	}
	// What a library looks like before a program with the counter opened it:
	// no history counted, and the counter at zero.
	before := func(record string, hits int) {
		t.Helper()
		if _, err := s.db.Exec("DELETE FROM recall_protocol"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("UPDATE entries SET recall_hits=? WHERE id=?", hits, record); err != nil {
			t.Fatal(err)
		}
	}
	reopen := func(record string) Entry {
		t.Helper()
		dir := s.Dir
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		opened, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		s = opened
		t.Cleanup(func() { _ = opened.Close() })
		stored, err := opened.Read(ctx, record)
		if err != nil {
			t.Fatal(err)
		}
		return stored.Entry
	}
	legacy(id)
	before(id, 0)
	// Three interruptions and three matches that interrupted nobody.
	if stored := reopen(id); stored.RecallHits != 6 {
		t.Fatal("stored history was not counted", stored.RecallHits)
	}
	stats, err := s.RecallStats(ctx, in.Scope)
	if err != nil || stats.LegacyWithHits != 1 || !stats.HistoryCounted {
		t.Fatal("the noisy legacy record is still invisible", stats.LegacyWithHits, stats.HistoryCounted, err)
	}
	// A record seen most often comes first when a claim is issued.
	if claim, _, err := s.IssueReviewClaim(ctx, "codex", in.Scope); err != nil || len(claim.EntryIDs) != 1 || claim.EntryIDs[0] != id {
		t.Fatal("the record with history is not offered first", claim.EntryIDs, err)
	} else if err := s.ReleaseReviewClaim(ctx, in.Scope, claim.Code); err != nil {
		t.Fatal(err)
	}
	// What happened since is added, and opening again does not count twice.
	if err := s.RecordRecallHits(ctx, matches); err != nil {
		t.Fatal(err)
	}
	if stored := reopen(id); stored.RecallHits != 7 {
		t.Fatal("history was counted twice, or the new hit was lost", stored.RecallHits)
	}
	// A count that is already higher is never lowered.
	before(id, 9)
	if stored := reopen(id); stored.RecallHits != 9 {
		t.Fatal("a higher count was lowered", stored.RecallHits)
	}
	// The history of a superseded version belongs to the current one: it starts
	// from what the record matched, not from zero.
	revised := in
	revised.PreviousID = id
	revised.Experience.Counterexample = "隔离实验中修订后的另一入口同样读取独立参数。"
	receipt, err := s.RecordExperience(ctx, revised)
	if err != nil || receipt.ID == id {
		t.Fatal("revision did not create a version", receipt.ID, err)
	}
	legacy(receipt.ID)
	before(receipt.ID, 0)
	if stored := reopen(receipt.ID); stored.RecallHits != 6 {
		t.Fatal("history did not follow the record into its new version", stored.RecallHits)
	}
}

// A library that counted its history through a program of this family still
// gets the column a decision needs when a later program opens it: recall_hits
// on review_decisions is added whatever recall_protocol says, so an upgraded
// library can be claimed and submitted. The synthetic library below stands
// for one that an earlier binary left with the marker already set and the
// column missing.
func TestOldLibraryWithCountedHistoryStillGetsTheDecisionHitColumn(t *testing.T) {
	s, p, in := deliveryFixture(t)
	id := s.currentID(t, in)
	matches, err := s.MatchExperiences(ctx, in.Scope, "WorkOrder.remark")
	if err != nil || len(matches) == 0 {
		t.Fatal(matches, err)
	}
	if err := s.ForceRecallState(ctx, id, RecallLegacy); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRecallHits(ctx, matches); err != nil {
		t.Fatal(err)
	}
	dir := s.Dir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = reopenLibrary(t, dir, id)
	// The marker the earlier program left, and the column it did not add.
	if _, err := s.db.Exec("INSERT INTO recall_protocol VALUES(1,1) ON CONFLICT(id) DO UPDATE SET version=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("ALTER TABLE review_decisions RENAME TO review_decisions_old"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TABLE review_decisions(id INTEGER PRIMARY KEY AUTOINCREMENT,scope TEXT NOT NULL,
  entry_id TEXT NOT NULL REFERENCES entries(id) ON DELETE CASCADE,claim_code TEXT NOT NULL,verdict TEXT NOT NULL,
  decision_json TEXT NOT NULL,recall_state INTEGER NOT NULL,created_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DROP TABLE review_decisions_old"); err != nil {
		t.Fatal(err)
	}
	dir = s.Dir
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = reopenLibrary(t, dir, id)
	var present bool
	if err := s.db.QueryRow("SELECT count(*)>0 FROM pragma_table_info('review_decisions') WHERE name='recall_hits'").Scan(&present); err != nil || !present {
		t.Fatal("the column was not added to a library whose history was already counted", present, err)
	}
	// The old library can still be claimed and submitted.
	claim, waiting, err := s.IssueReviewClaim(ctx, "codex", in.Scope)
	if err != nil || claim.Code == "" || waiting != 1 {
		t.Fatal("the legacy record of the old library was not claimable", waiting, err)
	}
	if _, err = s.SubmitReview(ctx, in.Scope, claim.Code, []ReviewDecision{{EntryID: id, Verdict: ReviewSilent, Changes: "规则太宽。"}}); err != nil {
		t.Fatal("a decision could not be submitted", err)
	}
	var hits int
	if err := s.db.QueryRow("SELECT recall_hits FROM review_decisions WHERE entry_id=?", id).Scan(&hits); err != nil || hits < 1 {
		t.Fatal("the decision did not store the hit count it saw", hits, err)
	}
	_ = p
}

// reopenLibrary opens the store again and registers cleanup, returning it.
func reopenLibrary(t *testing.T, dir, id string) *Store {
	t.Helper()
	opened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	if _, err := opened.Read(ctx, id); err != nil {
		t.Fatal(err)
	}
	return opened
}
