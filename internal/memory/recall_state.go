package memory

import (
	"context"
	"errors"
)

// Recall state decides whether a stored experience may interrupt work. Rows
// written before the state existed stay 0 and keep the behaviour they had.
const (
	RecallLegacy   = 0
	RecallPending  = 1
	RecallShadow   = 2
	RecallApproved = 3
	RecallSilent   = 4
	// RecallReminded is a fresh admission: one review admitted a record that
	// never interrupted. It matches and reminds once per association, but it
	// never joins a lookup challenge and never blocks a tool call. Records
	// admitted before this state existed keep RecallApproved and the
	// interrupting behaviour they already had.
	RecallReminded = 5
)

var recallStateNames = map[int]string{
	RecallLegacy:   "legacy",
	RecallPending:  "pending",
	RecallShadow:   "shadow",
	RecallApproved: "approved",
	RecallSilent:   "silent",
	RecallReminded: "reminded",
}

func RecallStateName(state int) string {
	if name, ok := recallStateNames[state]; ok {
		return name
	}
	return "unknown"
}

// recallMayInterrupt reports whether an entry may block a tool call and have
// its body delivered. Shadow entries match for logging only; a reminded entry
// delivers a short association reminder but never blocks.
func recallMayInterrupt(state int) bool {
	return state == RecallLegacy || state == RecallApproved
}

// recallIsMatched reports whether the wake-up index returns the entry at all.
func recallIsMatched(state int) bool {
	return state != RecallPending && state != RecallSilent
}

// ForceRecallState sets the recall state of one current entry directly,
// without samples or a review. It exists for fixtures and repair tooling; the
// reviewed path is ReviewSubmit.
func (s *Store) ForceRecallState(ctx context.Context, id string, state int) error {
	if _, ok := recallStateNames[state]; !ok {
		return errors.New("unknown recall state")
	}
	result, err := s.db.ExecContext(ctx, "UPDATE entries SET recall_state=? WHERE id=? AND current=1", state, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		err = errors.New("no current entry has the ID")
	}
	return err
}
