package hooks

import (
	"testing"

	"github.com/vaxjaz/memory-mcp/internal/memory"
)

// A review can be asked for while no reminder is waiting. Through the real
// events, the window is approved without a code, the service opens the claim
// for it, the window claims without a code, and its calls are approved from
// then on. The working session that opened the window is not taken for it.
func TestReviewOnDemandWindowIsApproved(t *testing.T) {
	s, r, p := trialFixture(t)
	pending := pendingForHook(t, s, p)
	cleanup := "mcp__decision-memory__memory_cleanup"
	approve := func(session, tool string, input map[string]any) bool {
		t.Helper()
		return handle(t, r, permission(p, session, tool, input))["decision"] == "approve"
	}
	window := map[string]any{"prompt": memory.ReviewDemandOpening}
	claim := map[string]any{"action": "review_claim", "scope": "project:demo"}
	if approve("main", cleanup, claim) {
		t.Fatal("the working session reviewed without opening a window")
	}
	if !approve("main", "CreateSession", window) {
		t.Fatal("the window asked for on demand was not approved")
	}
	if approve("main", cleanup, claim) {
		t.Fatal("the working session was taken for the window")
	}
	if !approve("window", cleanup, claim) {
		t.Fatal("the window could not claim without a code")
	}
	if !approve("window", "mcp__decision_memory__memory_read", map[string]any{"id": pending.ID}) {
		t.Fatal("the window's read was not approved")
	}
	if approve("window", "mcp__decision-memory__memory_experience_record", map[string]any{}) {
		t.Fatal("the window was allowed to write")
	}
	batch, err := s.ClaimReviewBatch(testCtx, "project:demo", "")
	if err != nil || batch.Code == "" || len(batch.Items) != 1 || batch.Items[0].ID != pending.ID {
		t.Fatal("the window did not get the record that was waiting", batch.Code, batch.Items, err)
	}
	// With nothing waiting, no window opens unasked.
	if err := s.ForceRecallState(testCtx, pending.ID, memory.RecallSilent); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseReviewClaim(testCtx, "project:demo", batch.Code); err != nil {
		t.Fatal(err)
	}
	if approve("main", "CreateSession", window) {
		t.Fatal("a window opened although nothing was waiting")
	}
}
