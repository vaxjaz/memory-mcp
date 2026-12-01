package memory

import (
	"fmt"
	"strings"
	"testing"
)

// manage puts a root under a management state the way a cleanup does when it
// archives or supersedes a record.
func manage(t *testing.T, s *Store, id, state string) {
	t.Helper()
	e, err := s.ResolveCurrent(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, `INSERT INTO managed_entries(root_id,state,reason,version) VALUES(?,?,?,1)
	  ON CONFLICT(root_id) DO UPDATE SET state=excluded.state,reason=excluded.reason,version=managed_entries.version+1`, e.RootID, state, "synthetic cleanup"); err != nil {
		t.Fatal(err)
	}
}

func joined(ids []string) string { return strings.Join(ids, ",") }

// Records a cleanup archived or superseded never interrupt, so there is nothing
// to decide about them: they are not claimed, not counted, and they do not
// hold a place in the queue.
func TestReviewQueueLeavesArchivedAndSupersededRecordsOut(t *testing.T) {
	s, project, in := experienceFixture(t)
	first := pendingForReview(t, s, project, "first", reviewFacts[0]).ID
	archived := pendingForReview(t, s, project, "archived", reviewFacts[1]).ID
	superseded := pendingForReview(t, s, project, "superseded", reviewFacts[2]).ID
	manage(t, s, archived, "archived")
	manage(t, s, superseded, "superseded")
	claim, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || waiting != 1 || joined(claim.EntryIDs) != first {
		t.Fatal("an archived or superseded record joined the queue", claim.EntryIDs, waiting, err)
	}
	if err := s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}

	// A legacy record that the stored history gave hits is reviewed first while
	// it is active, and leaves the queue the moment a cleanup archives it.
	legacy := recordAdmitted(t, s, in)
	if err := s.ForceRecallState(ctx, legacy.ID, RecallLegacy); err != nil {
		t.Fatal(err)
	}
	s.RecordRecallHits(ctx, []ExperienceMatch{{ID: legacy.ID}})
	stats, err := s.RecallStats(ctx, "project:demo")
	if err != nil || stats.Pending != 1 || stats.LegacyWithHits != 1 || stats.Inactive != 2 || len(stats.Records) != 2 {
		t.Fatal("statistics do not separate active records from the others", stats.Pending, stats.LegacyWithHits, stats.Inactive, stats.Records, err)
	}
	manage(t, s, legacy.ID, "archived")
	stats, err = s.RecallStats(ctx, "project:demo")
	if err != nil || stats.Pending != 1 || stats.LegacyWithHits != 0 || stats.Inactive != 3 || len(stats.Records) != 1 || stats.Records[0].ID != first {
		t.Fatal("an archived record is still counted as waiting", stats.Pending, stats.LegacyWithHits, stats.Inactive, stats.Records, err)
	}
	if roots, err := s.InactiveRoots(ctx, "project:demo"); err != nil || len(roots) != 3 {
		t.Fatal("inactive roots are not reported", roots, err)
	}
	claim, waiting, err = s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || waiting != 1 || joined(claim.EntryIDs) != first {
		t.Fatal("the archived legacy record was claimed first", claim.EntryIDs, waiting, err)
	}
}

// The real cleanup path leaves the same state: an archived record is not
// waiting for a review any more.
func TestCleanupArchiveRemovesARecordFromTheReviewQueue(t *testing.T) {
	s, project, _ := experienceFixture(t)
	waiting := pendingForReview(t, s, project, "cleanup", reviewFacts[0]).ID
	claim, n, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || n != 1 {
		t.Fatal("the record was not waiting", n, err)
	}
	if err := s.ReleaseReviewClaim(ctx, "project:demo", claim.Code); err != nil {
		t.Fatal(err)
	}
	// The evidence of a cleanup is a record that was read for it.
	read := approval(t, s, "project:demo", "The record this cleanup is based on")
	plan, err := s.PreviewCleanup(ctx, CleanupPreview{Scope: "project:demo", Operations: []CleanupOperation{
		{EntryID: waiting, Action: "archive", Reason: "A newer fact replaces it.", EvidenceIDs: []string{read.ID}}}})
	if err != nil {
		t.Fatal(err)
	}
	yes := approval(t, s, "project:demo", "Apply the displayed cleanup plan")
	if _, err = s.DecideCleanup(ctx, CleanupDecision{plan.ID, yes.ID, yes.Body}, false); err != nil {
		t.Fatal(err)
	}
	if claim, n, err := s.IssueReviewClaim(ctx, "zcode", "project:demo"); err != nil || n != 0 || claim.Code != "" {
		t.Fatal("an archived record still opened a review", claim.Code, n, err)
	}
}

// A record archived while a claim holds it leaves the claim when the window
// next claims, so the review completes without a decision that cannot be made.
func TestClaimDropsRecordsArchivedWhileItHoldsThem(t *testing.T) {
	s, project, _ := experienceFixture(t)
	ids := []string{}
	for i := 0; i < 2; i++ {
		ids = append(ids, pendingForReview(t, s, project, fmt.Sprint(i), reviewFacts[i]).ID)
	}
	claim, waiting, err := s.IssueReviewClaim(ctx, "zcode", "project:demo")
	if err != nil || waiting != 2 || joined(claim.EntryIDs) != joined(ids) {
		t.Fatal("the claim does not hold both records", claim.EntryIDs, waiting, err)
	}
	manage(t, s, ids[1], "archived")
	batch, err := s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || len(batch.Items) != 1 || batch.Items[0].ID != ids[0] || batch.Complete {
		t.Fatal("the archived record was handed to the review", batch.Items, batch.Complete, err)
	}
	var stored string
	if err = s.db.QueryRowContext(ctx, "SELECT entry_ids FROM review_claims WHERE code=?", claim.Code).Scan(&stored); err != nil || stored != `["`+ids[0]+`"]` {
		t.Fatal("the archived record stayed in the claim", stored, err)
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, []ReviewDecision{{EntryID: ids[1], Verdict: ReviewSilent, Changes: "nothing to decide"}}); err == nil {
		t.Fatal("a decision about the archived record was accepted")
	}
	if _, err = s.SubmitReview(ctx, "project:demo", claim.Code, []ReviewDecision{{EntryID: ids[0], Verdict: ReviewSilent, Changes: "规则太宽，命中都不该提醒。"}}); err != nil {
		t.Fatal(err)
	}
	batch, err = s.ClaimReviewBatch(ctx, "project:demo", claim.Code)
	if err != nil || !batch.Complete || len(batch.Items) != 0 {
		t.Fatal("the review waited for a decision about the archived record", batch.Items, batch.Complete, err)
	}
}
