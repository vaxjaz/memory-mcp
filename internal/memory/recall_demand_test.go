package memory

import (
	"fmt"
	"testing"
)

// A review can be asked for while no reminder is waiting, for example because
// the session started with an empty queue. The window then opens without a
// code, is approved, and is bound to the claim the service opens for it. The
// working session that opened the window still does not review itself.
func TestReviewOnDemandOpensWithoutAReminder(t *testing.T) {
	s, project, _ := experienceFixture(t)
	pending := pendingForReview(t, s, project, "0", reviewFacts[0])
	approve := func(tool, memoryTool, session string, input map[string]any) bool {
		t.Helper()
		ok, err := s.ReviewPermission(ctx, "zcode", "project:demo", session, tool, memoryTool, input)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	const cleanup = "mcp__decision-memory__memory_cleanup"
	window := map[string]any{"prompt": ReviewDemandOpening}
	claimCall := map[string]any{"action": "review_claim", "scope": "project:demo"}
	if active, _ := s.ActiveReviewClaim(ctx, "project:demo"); active != nil {
		t.Fatal("a claim exists before anybody asked", active)
	}
	// A working session that opened no window does not review itself.
	if approve(cleanup, "memory_cleanup", "main", claimCall) {
		t.Fatal("the working session reviewed without opening a window")
	}
	// It opens the window on demand: approved, with a claim opened for it.
	if !approve("CreateSession", "", "main", window) {
		t.Fatal("the window asked for on demand was refused")
	}
	active, err := s.ActiveReviewClaim(ctx, "project:demo")
	if err != nil || active == nil || active.State != reviewIssued {
		t.Fatal("no claim was opened for the window", active, err)
	}
	// The opener is still not taken for the window; the window claims with no
	// code, is bound, and gets the claim that was opened for it.
	if approve(cleanup, "memory_cleanup", "main", claimCall) {
		t.Fatal("the working session was taken for the window")
	}
	if !approve(cleanup, "memory_cleanup", "review", claimCall) {
		t.Fatal("the window could not claim without a code")
	}
	if bound, _ := s.ReviewSessionBound(ctx, "zcode", "project:demo", "review"); !bound {
		t.Fatal("the window was not bound to the claim")
	}
	batch, err := s.ClaimReviewBatch(ctx, "project:demo", "")
	if err != nil || batch.Code != active.Code || len(batch.Items) != 1 || batch.Items[0].ID != pending.ID {
		t.Fatal("the window did not get the claim opened for it", batch.Code, active.Code, err)
	}
	if !approve("mcp__decision-memory__memory_search", "memory_search", "review", map[string]any{"scope": "project:demo"}) {
		t.Fatal("the window's read was refused")
	}
	// While a window is reviewing, nobody opens a second one, with or without a code.
	if approve("CreateSession", "", "main", window) || approve("CreateSession", "", "other", map[string]any{"prompt": fmt.Sprintf(ReviewOpening, active.Code)}) {
		t.Fatal("a second window was opened while one is reviewing")
	}
	// A code another project issued, or none this project knows, is taken as a
	// review asked for on demand.
	if err := s.ReleaseReviewClaim(ctx, "project:demo", active.Code); err != nil {
		t.Fatal(err)
	}
	if !approve("CreateSession", "", "other", map[string]any{"prompt": fmt.Sprintf(ReviewOpening, "00000000000000000000000000000000")}) {
		t.Fatal("a window with an unknown code was refused")
	}
	next, _ := s.ActiveReviewClaim(ctx, "project:demo")
	if next == nil || next.Code == active.Code {
		t.Fatal("the second window did not get a claim of its own", next)
	}
	// With nothing waiting, no window opens unasked.
	if err := s.ForceRecallState(ctx, pending.ID, RecallSilent); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseReviewClaim(ctx, "project:demo", next.Code); err != nil {
		t.Fatal(err)
	}
	if approve("CreateSession", "", "main", window) {
		t.Fatal("a window opened although nothing was waiting")
	}
}
