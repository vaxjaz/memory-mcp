package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A recall review is the only way a stored experience earns the right to
// interrupt. New records wait in a queue; a session-start hook leases a batch
// and names a code; a separate review window redeems the code, judges each
// record and returns rules that are checked against real tool calls.

// ReviewPrefix opens the first message of a review window. The permission
// hook recognizes a window by it, so the reminder must quote it exactly.
const ReviewPrefix = "记忆复审 领取码 "

// ReviewOpening is the first message of a review window, with the claim code.
// The session that received the code pastes it as is, so the window needs no
// other instruction to start. It is one line on purpose: a session that pastes
// the message keeps the first line and may drop what follows it.
const ReviewOpening = ReviewPrefix + "%s 调用 memory_cleanup，action 填 review_claim，review_code 填这串领取码，然后严格按返回的 procedure 复审。"

// ReviewDemandOpening is the first message of a review window that is asked
// for while no reminder is waiting, for example because the session started
// with an empty queue. It names no code: the service issues the claim when
// the window opens. Any first message that opens with 记忆复审 and names no
// code this project issued is taken the same way.
const ReviewDemandOpening = "记忆复审：调用 memory_cleanup，action 填 review_claim，不带 review_code，领取本项目待复审的记录，然后严格按返回的 procedure 复审。"

// reviewWord opens the first message of every review window.
const reviewWord = "记忆复审"

const (
	reviewIssued   = "issued"
	reviewRedeemed = "redeemed"
	reviewReleased = "released"
	reviewExpired  = "expired"

	// reviewLease is how long a claim is held. A claim nobody redeems returns
	// its records to the queue after it; every review call from the bound
	// session extends it by the same span.
	reviewLease = 15 * time.Minute
	// reviewBatchSize is the number of records one claim covers at a time.
	reviewBatchSize = 5
	// reviewWindowEntries bounds what one review window handles in total.
	reviewWindowEntries = 20
	// A record deferred this many times moves to the back of the queue.
	reviewDeferralLimit = 2
)

const (
	ReviewRecall     = "recall"
	ReviewSilent     = "silent"
	ReviewUnverified = "unverified"
)

// HardBlockSessionCap bounds how often admitted experiences may block tool
// calls in one session. It is counted per session, not per context generation,
// so compaction does not reset it. Hits beyond it become a non-blocking hint.
const HardBlockSessionCap = 5

// ChallengeBudgetExhausted is the challenge outcome when the session already
// spent its hard blocks. No challenge row is created and nothing is delivered.
const ChallengeBudgetExhausted = "budget_exhausted"

func (s *Store) initRecallReview() error {
	if _, err := s.db.Exec(`
 CREATE TABLE IF NOT EXISTS review_claims(code TEXT PRIMARY KEY,host TEXT NOT NULL,scope TEXT NOT NULL,entry_ids TEXT NOT NULL,
  state TEXT NOT NULL,session TEXT NOT NULL DEFAULT '',opener TEXT NOT NULL DEFAULT '',
  round INTEGER NOT NULL DEFAULT 1,created_at TEXT NOT NULL,expires INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS review_claims_scope ON review_claims(scope,state,expires);
 CREATE INDEX IF NOT EXISTS review_claims_session ON review_claims(session,state);
 CREATE TABLE IF NOT EXISTS review_decisions(id INTEGER PRIMARY KEY AUTOINCREMENT,scope TEXT NOT NULL,
  entry_id TEXT NOT NULL REFERENCES entries(id) ON DELETE CASCADE,claim_code TEXT NOT NULL,verdict TEXT NOT NULL,
  decision_json TEXT NOT NULL,recall_state INTEGER NOT NULL,recall_hits INTEGER NOT NULL DEFAULT 0,created_at TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS review_decisions_claim ON review_decisions(claim_code,entry_id);
 CREATE TABLE IF NOT EXISTS recall_budget(host TEXT NOT NULL,scope TEXT NOT NULL,session TEXT NOT NULL,
  blocks INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(host,scope,session));
 CREATE TABLE IF NOT EXISTS recall_hints(host TEXT NOT NULL,scope TEXT NOT NULL,session TEXT NOT NULL,
  entry_id TEXT NOT NULL REFERENCES entries(id) ON DELETE CASCADE,cue_id TEXT NOT NULL,PRIMARY KEY(host,scope,session,entry_id,cue_id));
 CREATE TABLE IF NOT EXISTS recall_protocol(id INTEGER PRIMARY KEY CHECK(id=1),version INTEGER NOT NULL);`); err != nil {
		return err
	}
	// Version 1 has folded what the library stored before a recall counter
	// existed into recall_hits. Every later open only reads it.
	var version int
	err := s.db.QueryRow("SELECT version FROM recall_protocol WHERE id=1").Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return s.countStoredHistory()
	}
	if err != nil {
		return err
	}
	// A library whose history was already counted must still get the column a
	// decision needs: a program of this version opened it once, and an older
	// library that counted its history through another path did too.
	return s.ensureDecisionHitColumn()
}

// ensureDecisionHitColumn adds review_decisions.recall_hits when a library
// lacks it, whatever its recall_protocol row says. The PRAGMA probe keeps it
// idempotent on every later open.
func (s *Store) ensureDecisionHitColumn() error {
	if _, err := s.db.Exec(`ALTER TABLE review_decisions ADD COLUMN recall_hits INTEGER NOT NULL DEFAULT 0`); err == nil {
		return nil
	} else {
		var present bool
		if err := s.db.QueryRow("SELECT count(*)>0 FROM pragma_table_info('review_decisions') WHERE name='recall_hits'").Scan(&present); err != nil || !present {
			return err
		}
	}
	return nil
}

// countStoredHistory runs once per library, the first time a program with a
// recall counter opens it. It records that it ran, so the history is never
// counted twice and a hook pays one read from then on.
func (s *Store) countStoredHistory() error {
	// A library opened before this column lacks the hit count a decision saw;
	// 0 is the same as "no decision" for the shadow re-claim gate.
	if err := s.ensureDecisionHitColumn(); err != nil {
		return err
	}
	// The event log is created on first use; an older library may lack it.
	if err := s.InitHooks(context.Background()); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	err = tx.QueryRowContext(context.Background(), "SELECT version FROM recall_protocol WHERE id=1").Scan(&version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Another process may have opened the library first and done the work.
	if version >= 1 {
		return tx.Commit()
	}
	if err = countHistoricalHits(context.Background(), tx); err != nil {
		return err
	}
	if _, err = tx.ExecContext(context.Background(), "INSERT INTO recall_protocol VALUES(1,1) ON CONFLICT(id)DO UPDATE SET version=1"); err != nil {
		return err
	}
	return tx.Commit()
}

// countHistoricalHits folds the matches a library stored before the recall
// counter existed into recall_hits, so the records that interrupted most
// before an upgrade are the first a review sees. A challenge is one
// interruption of each of its records; an event log row without a challenge
// is one match that interrupted nobody. The log keeps only its newest rows
// and challenges are all there; one event is never counted twice. The count
// lands on the current version of the record's root and never lowers a count
// that is already there. Text that is not valid JSON is left out rather than
// failing the upgrade. A candidate an older program stored as a bare string
// counts as well.
func countHistoricalHits(ctx context.Context, q reviewQuerier) error {
	_, err := q.ExecContext(ctx, `WITH hit(entry_id, n) AS (
  SELECT CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.id') ELSE m.value END, count(*)
    FROM experience_challenges c, json_each(CASE WHEN json_valid(c.ids_json) THEN c.ids_json ELSE '[]' END) m GROUP BY 1
  UNION ALL
  SELECT CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.id') ELSE m.value END, count(*)
    FROM hook_runs h, json_each(CASE WHEN json_valid(h.detail) THEN json_extract(h.detail,'$.candidate_ids') ELSE '[]' END) m
    WHERE h.result='experience_probe' AND CASE WHEN json_valid(h.detail) THEN json_extract(h.detail,'$.challenge_id') END IS NULL
    GROUP BY 1),
 by_root AS (SELECT e.root_id, sum(hit.n) AS n FROM hit JOIN entries e ON e.id=hit.entry_id GROUP BY 1)
 UPDATE entries SET recall_hits=max(recall_hits,(SELECT n FROM by_root WHERE by_root.root_id=entries.root_id))
  WHERE current=1 AND EXISTS (SELECT 1 FROM by_root WHERE by_root.root_id=entries.root_id)`)
	return err
}

// reviewNotLeased keeps records that an unexpired claim already holds out of
// the queue. expires is stored as whole seconds, so the comparison is exact.
const reviewNotLeased = ` AND NOT EXISTS (SELECT 1 FROM review_claims c, json_each(c.entry_ids) je
  WHERE c.scope=entries.scope AND c.state IN ('issued','redeemed') AND c.expires>? AND je.value=entries.id)`

// reviewNotHeld is reviewNotLeased for a code issued again after its lease ran
// out. A claim a session start issued and nobody took holds nothing against
// it: only a review that is under way does, a claim another window redeemed or
// one a window was opened for.
const reviewNotHeld = ` AND NOT EXISTS (SELECT 1 FROM review_claims c, json_each(c.entry_ids) je
  WHERE c.scope=entries.scope AND c.state IN ('issued','redeemed') AND c.expires>? AND (c.state='redeemed' OR c.opener<>'') AND je.value=entries.id)`

const reviewIsExperience = ` AND needs_review=0 AND EXISTS (SELECT 1 FROM entry_profiles p WHERE p.entry_id=entries.id AND json_type(p.profile_json,'$.experience')='object')`

// reviewIsActive keeps archived and superseded records out of a review: they
// never interrupt, so a verdict on them changes nothing. A root without a
// governance row is active.
const reviewIsActive = ` AND NOT EXISTS (SELECT 1 FROM managed_entries m WHERE m.root_id=entries.root_id AND m.state<>'active')`

// Only experiences wait for a review. Agreements are confirmed by an owner and
// keep interrupting; records whose evidence moved are not reviewable here. A
// legacy record with hits, like a shadow, waits for an observation its latest
// decision has not judged yet: a hitless or repeatedly deferred legacy record
// is not re-offered until it matches again.
const reviewLegacyNoisy = ` FROM entries WHERE current=1` + reviewIsActive + ` AND scope=? AND kind='case' AND recall_state=0` + reviewIsExperience +
	` AND recall_hits > COALESCE((SELECT d.recall_hits FROM review_decisions d WHERE d.entry_id=entries.id ORDER BY d.id DESC LIMIT 1), 0)`

// reviewIsNominated keeps a plain pending record out of the review queue: a
// record is claimable only when it already has the recall rules a review
// would verify. A cue with entrances is the nomination; a record written
// without them stays readable and silent until its author resubmits with
// cues or a review is opened for other records and asks for it on demand.
const reviewIsNominated = ` AND EXISTS (
  SELECT 1 FROM json_each(CASE WHEN json_valid((SELECT p.profile_json FROM entry_profiles p WHERE p.entry_id=entries.id)) AND json_type((SELECT p.profile_json FROM entry_profiles p WHERE p.entry_id=entries.id),'$.experience.cues')='array'
    THEN json_extract((SELECT p.profile_json FROM entry_profiles p WHERE p.entry_id=entries.id),'$.experience.cues') ELSE '[]' END) cue_row
  WHERE json_type(cue_row.value,'$.matches')='array' AND json_array_length(cue_row.value,'$.matches')>0)`

const reviewPending = ` FROM entries WHERE current=1` + reviewIsActive + ` AND scope=? AND kind='case' AND recall_state=1` + reviewIsExperience + reviewIsNominated

// reviewShadow holds a record until it has an observation its latest decision
// has not judged yet: every decision stores the hit count it saw, and only a
// count above that makes the record claimable again. A fresh shadow with no
// hit has nothing for a second review to read and is not re-offered; one
// whose review keeps deferring it waits for the next hit, not for the next
// claim. The gate is the recorded count, never a number of sessions.
const reviewShadow = ` FROM entries WHERE current=1` + reviewIsActive + ` AND scope=? AND kind='case' AND recall_state=2` + reviewIsExperience +
	` AND recall_hits > COALESCE((SELECT d.recall_hits FROM review_decisions d WHERE d.entry_id=entries.id ORDER BY d.id DESC LIMIT 1), 0)`

// reviewDeferredOrder puts a record that was deferred reviewDeferralLimit
// times or more behind the others of its class. A shadow record with no hit
// yet is deferred, so it waits for evidence instead of blocking the queue.
var reviewDeferredOrder = fmt.Sprintf(` ORDER BY (SELECT count(*) FROM review_decisions d WHERE d.entry_id=entries.id AND d.verdict='%s')>=%d, write_order, id`, ReviewUnverified, reviewDeferralLimit)

// reviewClasses lists what a review may claim, most urgent first: legacy
// records that still interrupt and matched again since their last decision;
// pending records that carry recall rules in write order; shadow records,
// which wait for the review that asked for them to read what they matched.
// Every class that waits for a new observation — legacy and shadow alike —
// re-enters the queue only on a hit its latest decision has not judged. A
// pending record without cue rules is not claimable: plain W stays searchable
// and silent until an explicit nomination brings it into the queue.
var reviewClasses = []struct{ from, order string }{
	{reviewLegacyNoisy, " ORDER BY recall_hits DESC, write_order, id"},
	{reviewPending, reviewDeferredOrder},
	{reviewShadow, reviewDeferredOrder},
}

// reviewQueue lists the records a review may claim, best first, at most limit
// of them. Records an unexpired claim holds, and those this claim already
// decided, are left out.
func reviewQueue(ctx context.Context, q dbQuerier, scope, claim string, now int64, limit int) ([]string, error) {
	return reviewQueueWhere(ctx, q, scope, claim, now, limit, reviewNotLeased, []string{})
}

// reviewQueueWhere is reviewQueue with the rule for what holds a record, and
// records to leave out besides the ones the claim decided.
func reviewQueueWhere(ctx context.Context, q dbQuerier, scope, claim string, now int64, limit int, held string, skip []string) ([]string, error) {
	decided := ` AND id NOT IN (SELECT entry_id FROM review_decisions WHERE claim_code=?)`
	args := []any{scope, now, claim}
	if len(skip) > 0 {
		encoded, err := encodeReviewIDs(skip)
		if err != nil {
			return nil, err
		}
		decided += ` AND id NOT IN (SELECT value FROM json_each(?))`
		args = append(args, encoded)
	}
	ids := []string{}
	for _, class := range reviewClasses {
		rows, err := q.QueryContext(ctx, "SELECT id"+class.from+held+decided+class.order+" LIMIT ?", append(append([]any{}, args...), limit-len(ids))...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		if len(ids) >= limit {
			return ids, nil
		}
	}
	return ids, nil
}

func reviewQueueSize(ctx context.Context, q dbQuerier, scope string, now int64) (int, error) {
	query, args := "SELECT ", []any{}
	for i, class := range reviewClasses {
		if i > 0 {
			query += "+"
		}
		query += "(SELECT count(*)" + class.from + reviewNotLeased + ")"
		args = append(args, scope, now)
	}
	var n int
	err := q.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// reviewQuerier is satisfied by the pool and by an open write transaction.
type reviewQuerier interface {
	dbQuerier
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// expireReviewClaims retires leases that ran out, inside the caller's transaction.
func expireReviewClaims(ctx context.Context, q reviewQuerier, now int64) error {
	_, err := q.ExecContext(ctx, "UPDATE review_claims SET state='expired' WHERE state IN ('issued','redeemed') AND expires<=?", now)
	return err
}

type ReviewClaim struct {
	Code       string   `json:"code"`
	Scope      string   `json:"scope"`
	EntryIDs   []string `json:"entry_ids"`
	State      string   `json:"state"`
	Round      int      `json:"round"`
	CreatedAt  string   `json:"created_at"`
	LeaseUntil string   `json:"lease_until"`
}

// IssueReviewClaim leases the next batch for a project and returns its code.
// A project holds at most one unexpired claim, issued or redeemed: a review
// window that starts its own session therefore finds nothing left to claim,
// and parallel sessions never open two windows for the same queue.
func (s *Store) IssueReviewClaim(ctx context.Context, host, scope string) (ReviewClaim, int, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return ReviewClaim{}, 0, err
	}
	defer tx.Rollback()
	claim, remaining, err := issueReviewClaim(ctx, tx, host, scope, time.Now().UTC())
	if err != nil || claim.Code == "" {
		return ReviewClaim{}, remaining, err
	}
	return claim, remaining, tx.Commit()
}

// issueReviewClaim is IssueReviewClaim inside the caller's transaction.
func issueReviewClaim(ctx context.Context, q reviewQuerier, host, scope string, now time.Time) (ReviewClaim, int, error) {
	if err := expireReviewClaims(ctx, q, now.Unix()); err != nil {
		return ReviewClaim{}, 0, err
	}
	var active int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE scope=? AND state IN ('issued','redeemed')", scope).Scan(&active); err != nil {
		return ReviewClaim{}, 0, err
	}
	remaining, err := reviewQueueSize(ctx, q, scope, now.Unix())
	if err != nil || active > 0 || remaining == 0 {
		return ReviewClaim{}, remaining, err
	}
	ids, err := reviewQueue(ctx, q, scope, "", now.Unix(), reviewBatchSize)
	if err != nil || len(ids) == 0 {
		return ReviewClaim{}, remaining, err
	}
	encoded, _ := json.Marshal(ids)
	code := experienceNonce()
	lease := now.Add(reviewLease)
	if _, err = q.ExecContext(ctx, "INSERT INTO review_claims(code,host,scope,entry_ids,state,created_at,expires)VALUES(?,?,?,?,?,?,?)",
		code, host, scope, string(encoded), reviewIssued, now.Format(time.RFC3339Nano), lease.Unix()); err != nil {
		return ReviewClaim{}, remaining, err
	}
	return ReviewClaim{Code: code, Scope: scope, EntryIDs: ids, State: reviewIssued, Round: 1, CreatedAt: now.Format(time.RFC3339Nano), LeaseUntil: lease.Format(time.RFC3339)}, remaining, nil
}

// issuedReviewCode is the claim a session start issued for a project and
// nobody has taken yet, or "".
func issuedReviewCode(ctx context.Context, q reviewQuerier, scope string, now time.Time) (string, error) {
	var code string
	err := q.QueryRowContext(ctx, "SELECT code FROM review_claims WHERE scope=? AND state=? AND expires>? ORDER BY created_at DESC LIMIT 1", scope, reviewIssued, now.Unix()).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return code, err
}

// ActiveReviewClaim reports the claim that keeps a project's queue leased.
func (s *Store) ActiveReviewClaim(ctx context.Context, scope string) (*ReviewClaim, error) {
	now := time.Now().UTC()
	var c ReviewClaim
	var ids string
	var expires int64
	err := s.db.QueryRowContext(ctx, "SELECT code,entry_ids,state,round,created_at,expires FROM review_claims WHERE scope=? AND state IN ('issued','redeemed') AND expires>? ORDER BY created_at DESC LIMIT 1", scope, now.Unix()).
		Scan(&c.Code, &ids, &c.State, &c.Round, &c.CreatedAt, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Scope = scope
	c.LeaseUntil = time.Unix(expires, 0).UTC().Format(time.RFC3339)
	return &c, json.Unmarshal([]byte(ids), &c.EntryIDs)
}

// ReleaseReviewClaim ends a claim early, so the next session start can lease
// the rest of the queue instead of waiting for the lease to run out.
func (s *Store) ReleaseReviewClaim(ctx context.Context, scope, code string) error {
	result, err := s.db.ExecContext(ctx, "UPDATE review_claims SET state=? WHERE code=? AND scope=? AND state IN ('issued','redeemed')", reviewReleased, code, scope)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		// A code this project never issued is refused in the words of the other
		// review actions, so a window that mistyped it is told what to copy.
		var known int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE code=? AND scope=?", code, scope).Scan(&known); err != nil {
			return err
		}
		if known == 0 {
			return errors.New(unknownReviewCode(ctx, s.db, scope, code))
		}
		return errors.New("no active review claim has the code in this project; it expired, was released, or belongs to another project")
	}
	return nil
}

// ReviewCodeFromPrompt extracts the claim code from the first message of a
// review window. The message must open with the review prefix.
func ReviewCodeFromPrompt(prompt string) (string, bool) {
	prompt = strings.TrimSpace(prompt)
	if !strings.HasPrefix(prompt, strings.TrimSpace(ReviewPrefix)) {
		return "", false
	}
	fields := strings.Fields(strings.TrimPrefix(prompt, strings.TrimSpace(ReviewPrefix)))
	if len(fields) == 0 || len(fields[0]) != 32 || strings.Trim(fields[0], "0123456789abcdef") != "" {
		return "", false
	}
	return fields[0], true
}

// reviewOpening reads the first message of a window. ok reports that it opens
// a review: the message must open with 记忆复审. code is the claim it names,
// or "" when the review is asked for on demand, because no reminder was
// waiting or the code is not one this project issued.
func reviewOpening(prompt string) (code string, ok bool) {
	prompt = strings.TrimSpace(prompt)
	if !strings.HasPrefix(prompt, reviewWord) {
		return "", false
	}
	code, _ = ReviewCodeFromPrompt(prompt)
	return code, true
}

// openReviewOnDemand approves the window of a review that nobody was reminded
// about, and gets its claim ready: the one a session start issued and nobody
// has used, or a new one. It records the asking session as the opener, so
// that session is not taken for the window afterwards. It refuses while
// another window is reviewing, and when nothing is waiting: a window with
// nothing to do should not open unasked.
func (s *Store) openReviewOnDemand(ctx context.Context, host, scope, session string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if err = expireReviewClaims(ctx, tx, now.Unix()); err != nil {
		return false, err
	}
	var reviewing int
	if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE scope=? AND state=?", scope, reviewRedeemed).Scan(&reviewing); err != nil || reviewing > 0 {
		return false, err
	}
	code, err := issuedReviewCode(ctx, tx, scope, now)
	if err != nil {
		return false, err
	}
	if code == "" {
		claim, _, er := issueReviewClaim(ctx, tx, host, scope, now)
		if er != nil {
			return false, er
		}
		code = claim.Code
	}
	if code == "" {
		return false, nil
	}
	if _, err = tx.ExecContext(ctx, "UPDATE review_claims SET opener=? WHERE code=?", session, code); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// RedeemReviewOnDemand binds the window of an on-demand review to the claim
// opened for it. Only a session for which a window was opened may redeem
// without a code. The opener itself is refused, and so is a session when
// nobody opened a window: the review is done in the window, not in the
// working session.
func (s *Store) RedeemReviewOnDemand(ctx context.Context, host, scope, session string) (bool, error) {
	if session == "" {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if err = expireReviewClaims(ctx, tx, now.Unix()); err != nil {
		return false, err
	}
	var code, opener string
	err = tx.QueryRowContext(ctx, "SELECT code,opener FROM review_claims WHERE scope=? AND opener<>'' AND state IN ('issued','redeemed') AND expires>? ORDER BY created_at DESC LIMIT 1", scope, now.Unix()).Scan(&code, &opener)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if opener == session {
		return false, nil
	}
	if ok, _, er := redeemReviewCode(ctx, tx, host, scope, session, code, now); er != nil || !ok {
		return false, er
	}
	return true, tx.Commit()
}

// redeemReviewCode makes a claim usable and hands it to a session, inside the
// caller's transaction:
//
//   - an issued claim, or the claim this session already holds, is renewed;
//   - a claim that ran out or was released is issued again under its code when
//     no other review is under way, so a code quoted in an older session still
//     opens a review. It keeps the batch its window was working on;
//   - a claim another session holds is left alone.
//
// refusal says why ok is false, in words a review window can act on. An empty
// session redeems without binding, for the tool call itself, which arrives
// without a session: the permission hook and the window's opening bind it.
func redeemReviewCode(ctx context.Context, q reviewQuerier, host, scope, session, code string, now time.Time) (ok bool, refusal string, err error) {
	if code == "" {
		return false, "no review code was given", nil
	}
	if err := expireReviewClaims(ctx, q, now.Unix()); err != nil {
		return false, "", err
	}
	var state, bound string
	var leaseEnd int64
	err = q.QueryRowContext(ctx, "SELECT state,session,expires FROM review_claims WHERE code=? AND scope=?", code, scope).Scan(&state, &bound, &leaseEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return false, unknownReviewCode(ctx, q, scope, code), nil
	}
	if err != nil {
		return false, "", err
	}
	switch {
	case state == reviewIssued && bound == "", state == reviewRedeemed && (bound == "" || bound == session || session == ""):
	case state == reviewExpired || state == reviewReleased:
		// Only a review that is under way holds the queue. A claim a session
		// start issued and nobody took does not: it is released below, once
		// there is something to issue again.
		holding, er := reviewUnderWay(ctx, q, scope, code)
		if er != nil {
			return false, "", er
		}
		if holding {
			return false, claimEnded(state, leaseEnd) + " and another review window holds the project's queue; do not submit for this code again", nil
		}
		ids, er := reviewBatchToResume(ctx, q, scope, code, now.Unix())
		if er != nil {
			return false, "", er
		}
		if len(ids) == 0 {
			return false, claimEnded(state, leaseEnd) + " and nothing is left to review for it", nil
		}
		if er = releaseUntakenClaims(ctx, q, scope, code); er != nil {
			return false, "", er
		}
		// Records this code already judged stay out. The session keeps the
		// claim: the window that worked on the batch is the one resuming it.
		encoded, _ := json.Marshal(ids)
		if _, err = q.ExecContext(ctx, "UPDATE review_claims SET entry_ids=?,round=1,created_at=? WHERE code=?", string(encoded), now.Format(time.RFC3339Nano), code); err != nil {
			return false, "", err
		}
	default:
		return false, fmt.Sprintf("the claim is held by another review window until %s", time.Unix(leaseEnd, 0).UTC().Format(time.RFC3339)), nil
	}
	// A tool call arrives with neither session nor host: it keeps both as the
	// permission hook left them.
	_, err = q.ExecContext(ctx, `UPDATE review_claims SET state=?,session=CASE WHEN ?='' THEN session ELSE ? END,
  host=CASE WHEN ?='' THEN host ELSE ? END,expires=? WHERE code=?`,
		reviewRedeemed, session, session, host, host, now.Add(reviewLease).Unix(), code)
	return err == nil, "", err
}

// claimEnded says why a claim is no longer active, for a refusal: its lease
// ran out at a time, or it was released.
func claimEnded(state string, leaseEnd int64) string {
	if state == reviewReleased {
		return "the claim of this code was released"
	}
	return fmt.Sprintf("the lease of this code ran out at %s", time.Unix(leaseEnd, 0).UTC().Format(time.RFC3339))
}

// unknownReviewCode says that the code a window sent is not one this project
// issued, and what the window is to copy instead. A code reaches the service
// through a person or a model retyping 32 digits, so the shape of the code
// sent is reported when it is off. Every code the service issues has 32
// digits, so a shorter one is a copy that lost a digit, never a claim. When
// one claim of this project differs from the code sent by one character, the
// refusal names it: a window that lost a digit goes on at once instead of
// reading the refusal as a fault of the claim and waiting for its lease.
func unknownReviewCode(ctx context.Context, q reviewQuerier, scope, code string) string {
	shape := ""
	if len(code) != 32 {
		shape = fmt.Sprintf(" (a code has 32 hexadecimal digits and the code sent has %d characters, so a digit is missing or mistyped)", len(code))
	} else if strings.Trim(code, "0123456789abcdef") != "" {
		shape = " (a code has 32 hexadecimal digits, 0-9 and a-f)"
	}
	if claim, err := nearReviewCode(ctx, q, scope, code); err == nil && claim != "" {
		return "review code " + code + " is not one this project issued" + shape + "; one claim this project issued differs from the code sent by one character: " + claim + ". Copy that code exactly"
	}
	return "review code " + code + " is not one this project issued" + shape + "; copy the code field of the last review_claim result exactly, or call review_claim without review_code from the review window"
}

// nearReviewCode is the one claim of a project whose code differs from the
// code sent by one character, when there is exactly one such claim. Whoever
// sent the code knows all but one digit of it already, so naming it gives
// nothing away. A claim of another project is never named.
func nearReviewCode(ctx context.Context, q reviewQuerier, scope, code string) (string, error) {
	if code == "" {
		return "", nil
	}
	rows, err := q.QueryContext(ctx, "SELECT code FROM review_claims WHERE scope=? AND length(code)=32", scope)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var near string
	for rows.Next() {
		var issued string
		if err = rows.Scan(&issued); err != nil {
			return "", err
		}
		if !oneCharacterApart(issued, code) {
			continue
		}
		if near != "" {
			return "", nil
		}
		near = issued
	}
	return near, rows.Err()
}

// oneCharacterApart reports whether a is b with one character deleted,
// inserted or replaced. Codes are hexadecimal digits, so bytes are characters.
func oneCharacterApart(a, b string) bool {
	switch len(a) - len(b) {
	case 0:
		apart := 0
		for i := 0; i < len(a); i++ {
			if a[i] != b[i] {
				if apart++; apart > 1 {
					return false
				}
			}
		}
		return apart == 1
	case 1:
		return oneInserted(a, b)
	case -1:
		return oneInserted(b, a)
	}
	return false
}

// oneInserted reports whether longer is shorter with one character inserted.
func oneInserted(longer, shorter string) bool {
	i := 0
	for i < len(shorter) && longer[i] == shorter[i] {
		i++
	}
	return longer[i+1:] == shorter[i:]
}

// reviewUnderWay reports whether a review other than code holds the queue of a
// project: a claim another window redeemed, or one a window was opened for.
func reviewUnderWay(ctx context.Context, q reviewQuerier, scope, code string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE scope=? AND code<>? AND (state=? OR (state=? AND opener<>''))", scope, code, reviewRedeemed, reviewIssued).Scan(&n)
	return n > 0, err
}

// releaseUntakenClaims returns the records of the claims a session start
// issued and nobody took, which is what a session start leaves behind when it
// comes while another code's lease ran out. Such a claim holds nothing; its
// code still opens a review later, as a code that ran out does.
func releaseUntakenClaims(ctx context.Context, q reviewQuerier, scope, code string) error {
	_, err := q.ExecContext(ctx, "UPDATE review_claims SET state=? WHERE scope=? AND code<>? AND state=? AND opener=''", reviewReleased, scope, code, reviewIssued)
	return err
}

// reviewBatchToResume is what a code issued again after its lease ran out
// takes: the records of the batch its window was working on that are still
// live and undecided, in the claim's order, then what the claim may take next
// from the queue.
func reviewBatchToResume(ctx context.Context, q reviewQuerier, scope, code string, now int64) ([]string, error) {
	var encoded string
	if err := q.QueryRowContext(ctx, "SELECT entry_ids FROM review_claims WHERE code=? AND scope=?", code, scope).Scan(&encoded); err != nil {
		return nil, err
	}
	var stored []string
	if err := json.Unmarshal([]byte(encoded), &stored); err != nil {
		return nil, err
	}
	live, err := reviewLive(ctx, q, stored)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	if len(live) > 0 {
		kept, _ := encodeReviewIDs(live)
		rows, err := q.QueryContext(ctx, "SELECT DISTINCT entry_id FROM review_decisions WHERE claim_code=? AND entry_id IN (SELECT value FROM json_each(?))", code, kept)
		if err != nil {
			return nil, err
		}
		decided := map[string]bool{}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			decided[id] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		for _, id := range live {
			if !decided[id] {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) >= reviewBatchSize {
		return ids, nil
	}
	rest, err := reviewQueueWhere(ctx, q, scope, code, now, reviewBatchSize-len(ids), reviewNotHeld, ids)
	if err != nil {
		return nil, err
	}
	return append(ids, rest...), nil
}

// RedeemReviewCode binds the session that asked for a claim to that claim.
// The permission hook calls it before the review tool runs, which is the only
// point where the session of an MCP call is visible to the service.
func (s *Store) RedeemReviewCode(ctx context.Context, host, scope, session, code string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	ok, _, err := redeemReviewCode(ctx, tx, host, scope, session, code, time.Now().UTC())
	if err != nil || !ok {
		return false, err
	}
	return true, tx.Commit()
}

// RenewReviewSession extends the lease of the claim a session redeemed and
// reports whether the session holds one that has not run out.
func (s *Store) RenewReviewSession(ctx context.Context, host, scope, session string) (bool, error) {
	if session == "" {
		return false, nil
	}
	now := time.Now().UTC()
	result, err := s.db.ExecContext(ctx, "UPDATE review_claims SET expires=? WHERE session=? AND host=? AND scope=? AND state=? AND expires>?",
		now.Add(reviewLease).Unix(), session, host, scope, reviewRedeemed, now.Unix())
	if err != nil {
		return false, err
	}
	n, _ := result.RowsAffected()
	return n == 1, nil
}

// ReviewSessionBound reports whether a session is a review window holding an
// unexpired claim. Such a session is not woken: admitted cues must not block
// its own reads, and its lookups must not count as deliveries.
//
// The check also extends the claim. A review can read code for a long time
// between two memory calls; a window that keeps working keeps its lease, and
// only one that has done nothing for reviewLease loses it.
func (s *Store) ReviewSessionBound(ctx context.Context, host, scope, session string) (bool, error) {
	return s.RenewReviewSession(ctx, host, scope, session)
}

// ReviewSessionWasBound reports whether a session was ever bound to a claim of
// this project, lease run out or not. It extends nothing. It lets a window
// whose lease ran out hand in its work without waiting for the user: the tool
// then accepts the submission or says why not, which it knows better than a
// refusal here.
func (s *Store) ReviewSessionWasBound(ctx context.Context, host, scope, session string) (bool, error) {
	if session == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE session=? AND host=? AND scope=?", session, host, scope).Scan(&n)
	return n > 0, err
}

// ReviewOpeningFromPrompt reads the first message of a review window: ok
// reports that it opens with 记忆复审, and code is the claim it names, or ""
// when the review is asked for on demand.
func ReviewOpeningFromPrompt(prompt string) (code string, ok bool) {
	return reviewOpening(prompt)
}

// BindReviewWindow makes the session that submitted a review opening the
// window of the claim the opening names, whatever the host's permission mode.
// The permission event used to be the only place a session was bound to a
// claim, and a host mode that approves a review window's calls without asking
// never emits it: there the lease could not see the window's work and ran out
// reviewLease after every claim. The prompt event comes in every mode.
//
// With a code, the session takes that claim as the permission hook would let
// it. Without one, the review is asked for on demand: the claim nobody has
// used, or a new one, becomes this window's, unless another window is
// reviewing or nothing is waiting. A message that does not open with 记忆复审
// binds nothing. refusal says why an opening did not bind.
func (s *Store) BindReviewWindow(ctx context.Context, host, scope, session, prompt string) (bound bool, refusal string, err error) {
	code, ok := ReviewOpeningFromPrompt(prompt)
	if !ok || session == "" {
		return false, "", nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if code == "" {
		if err = expireReviewClaims(ctx, tx, now.Unix()); err != nil {
			return false, "", err
		}
		var reviewing int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE scope=? AND state=?", scope, reviewRedeemed).Scan(&reviewing); err != nil || reviewing > 0 {
			return false, "another review window is reviewing this project", err
		}
		if code, err = issuedReviewCode(ctx, tx, scope, now); err != nil {
			return false, "", err
		}
		if code == "" {
			claim, _, er := issueReviewClaim(ctx, tx, host, scope, now)
			if er != nil {
				return false, "", er
			}
			code = claim.Code
		}
		if code == "" {
			return false, "nothing is waiting for a review in this project", nil
		}
	}
	if bound, refusal, err = redeemReviewCode(ctx, tx, host, scope, session, code, now); err != nil || !bound {
		return false, refusal, err
	}
	return true, "", tx.Commit()
}

// ReviewPermission decides whether a permission request belongs to a review
// window. It only ever approves; anything else is left to the host, and so is
// every error, so a fault in this check can never widen access.
//
//   - CreateSession whose first message opens with 记忆复审. With a code this
//     project issued, the window takes the claim of a reminder. Without one,
//     or with a code this project did not issue, the review is asked for on
//     demand: the window gets the claim nobody has used, or a new one. A
//     session that ever held a claim never gets a window approved: a review
//     does not open another review.
//   - memory_cleanup with action review_claim: the asking session is bound to
//     the claim, with its code or, for a window opened on demand, without
//     one. The session that opened the window is refused: the review is done
//     in the window, not in the working session that asked for it.
//   - the other review actions and the read-only memory tools, from a session
//     that holds an unexpired claim.
//   - every review action, a window that holds a claim or held one, whatever
//     became of its lease: the tool accepts a late submission or says why not,
//     which it knows better than a refusal here.
//
// The two write tools and every other tool are never approved here.
func (s *Store) ReviewPermission(ctx context.Context, host, scope, session, tool, memoryTool string, input map[string]any) (bool, error) {
	text := func(key string) string {
		v, _ := input[key].(string)
		return v
	}
	switch {
	case tool == "CreateSession":
		code, ok := reviewOpening(text("prompt"))
		if !ok {
			return false, nil
		}
		var held int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE session=? AND scope=?", session, scope).Scan(&held); err != nil || held > 0 {
			return false, err
		}
		if code != "" {
			var n int
			err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE code=? AND scope=? AND state IN (?,?,?)", code, scope, reviewIssued, reviewExpired, reviewReleased).Scan(&n)
			if err != nil {
				return false, err
			}
			if n == 1 {
				_, err = s.db.ExecContext(ctx, "UPDATE review_claims SET opener=? WHERE code=?", session, code)
				return err == nil, err
			}
		}
		return s.openReviewOnDemand(ctx, host, scope, session)
	case memoryTool == "memory_cleanup" && text("action") == "review_claim":
		// A claim another window holds is never handed to this session on the
		// service's word; the user decides.
		if held, er := s.claimHeldElsewhere(ctx, scope, session, text("review_code")); er != nil || held {
			return false, er
		}
		// A window that holds a claim, or held one, keeps claiming: with its
		// code, with a code it mistyped or without one.
		if window, er := s.reviewWindowSession(ctx, host, scope, session); er != nil || window {
			return window, er
		}
		if text("review_code") == "" {
			return s.RedeemReviewOnDemand(ctx, host, scope, session)
		}
		var opener string
		if err := s.db.QueryRowContext(ctx, "SELECT opener FROM review_claims WHERE code=? AND scope=?", text("review_code"), scope).Scan(&opener); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		} else if opener != "" && opener == session {
			return false, nil
		}
		return s.RedeemReviewCode(ctx, host, scope, session, text("review_code"))
	case memoryTool == "memory_cleanup" && strings.HasPrefix(text("action")+" ", "review_"):
		return s.reviewWindowSession(ctx, host, scope, session)
	case memoryTool == "memory_bootstrap" || memoryTool == "memory_experience_lookup" || memoryTool == "memory_search" || memoryTool == "memory_read":
		return s.reviewWindowSession(ctx, host, scope, session)
	}
	return false, nil
}

// reviewWindowSession approves the review work of a session that holds a
// claim, extending it, or held one and saw its lease run out.
func (s *Store) reviewWindowSession(ctx context.Context, host, scope, session string) (bool, error) {
	if held, err := s.RenewReviewSession(ctx, host, scope, session); held || err != nil {
		return held, err
	}
	return s.ReviewSessionWasBound(ctx, host, scope, session)
}

// claimHeldElsewhere reports whether a code names an unexpired claim that is
// bound to a session other than session.
func (s *Store) claimHeldElsewhere(ctx context.Context, scope, session, code string) (bool, error) {
	if code == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE code=? AND scope=? AND state=? AND expires>? AND session<>'' AND session<>?", code, scope, reviewRedeemed, time.Now().UTC().Unix(), session).Scan(&n)
	return n > 0, err
}

// RecordRecallHits counts one wake-up match per record and cue, so noisy
// records can be reviewed first. The hook calls it once per matched tool call.
func (s *Store) RecordRecallHits(ctx context.Context, matches []ExperienceMatch) error {
	seen := map[string]bool{}
	ids := []string{}
	for _, m := range matches {
		if !seen[m.ID] {
			seen[m.ID] = true
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	encoded, _ := json.Marshal(ids)
	_, err := s.db.ExecContext(ctx, "UPDATE entries SET recall_hits=recall_hits+1 WHERE id IN (SELECT value FROM json_each(?))", string(encoded))
	return err
}

// RecordRecallHitsForCall is RecordRecallHits with the tool-use ID of the
// call the matches came from. The identity rows it writes carry no input,
// result or command, only the call ID and the matched record.
func (s *Store) RecordRecallHitsForCall(ctx context.Context, callID string, matches []ExperienceMatch) error {
	if callID == "" || len(callID) > 512 {
		return s.RecordRecallHits(ctx, matches)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS recall_hit_calls(call TEXT PRIMARY KEY,entry_ids TEXT NOT NULL,created_at TEXT NOT NULL)`); err != nil {
		return err
	}
	var stored string
	err = tx.QueryRowContext(ctx, "SELECT entry_ids FROM recall_hit_calls WHERE call=?", callID).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var before []string
	if err == nil && json.Unmarshal([]byte(stored), &before) == nil && len(before) > 0 {
		// A retry under the same call ID: only records this call had not
		// matched yet are new. Counting is best effort; a fault here changes
		// an order, never a delivery.
		seen := map[string]bool{}
		ids := []string{}
		for _, m := range matches {
			if !seen[m.ID] {
				seen[m.ID] = true
				ids = append(ids, m.ID)
			}
		}
		fresh := []string{}
		for _, id := range ids {
			known := false
			for _, old := range before {
				if old == id {
					known = true
					break
				}
			}
			if !known {
				fresh = append(fresh, id)
			}
		}
		if len(fresh) == 0 {
			return tx.Commit()
		}
		all, _ := json.Marshal(append(append([]string(nil), before...), fresh...))
		if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO recall_hit_calls(call,entry_ids,created_at)VALUES(?,?,?)", callID, string(all), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		encoded, _ := json.Marshal(fresh)
		_, err = tx.ExecContext(ctx, "UPDATE entries SET recall_hits=recall_hits+1 WHERE id IN (SELECT value FROM json_each(?))", string(encoded))
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	seen := map[string]bool{}
	ids := []string{}
	for _, m := range matches {
		if !seen[m.ID] {
			seen[m.ID] = true
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return tx.Commit()
	}
	encoded, _ := json.Marshal(ids)
	if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO recall_hit_calls(call,entry_ids,created_at)VALUES(?,?,?)", callID, string(encoded), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE entries SET recall_hits=recall_hits+1 WHERE id IN (SELECT value FROM json_each(?))", string(encoded))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ReviewItem is one record of a review batch, with what the review needs.
type ReviewItem struct {
	ID             string          `json:"id"`
	Title          string          `json:"title"`
	RecallState    int             `json:"recall_state"`
	RecallStatus   string          `json:"recall_status"`
	RecallHits     int             `json:"recall_hits"`
	CreatedAt      string          `json:"created_at,omitempty"`
	FutureDecision string          `json:"future_decision,omitempty"`
	Experience     *ExperienceBody `json:"experience"`
	// Cues are the record's current rules; a recall verdict replaces them.
	Cues []ExperienceCue `json:"cues,omitempty"`
	// Matches count what the record matched so far, per tool and entrance,
	// from the probe log, which keeps only its newest rows. They are a
	// summary: whether a hit was wanted is judged from the sessions.
	Matches []EntranceStat `json:"matches"`
	// Sessions are the newest sessions whose calls matched the record, for
	// the review to read. A hit is wanted or not by what the session was
	// doing, which only the session tells.
	Sessions []string `json:"sessions"`
	// Changes is what the review wrote when it asked for the shadow: the
	// check, choice or conclusion the experience claims to change. The
	// review reads a session for that judgment.
	Changes string `json:"changes,omitempty"`
	// HitsWithoutDetail counts the hits of recall_hits that the probe log
	// cannot show: counted by an earlier program, which logged no row for a
	// shadow hit that shared a call with an admitted record, or gone with the
	// oldest rows of the log. They carry no tool and no session, so a review
	// cannot read them.
	HitsWithoutDetail int `json:"hits_without_detail"`
}

// reviewLive keeps the records of a claim that can still be reviewed, in the
// claim's order.
func reviewLive(ctx context.Context, q dbQuerier, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return ids, nil
	}
	encoded, err := encodeReviewIDs(ids)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, "SELECT id FROM entries WHERE current=1"+reviewIsActive+" AND id IN (SELECT value FROM json_each(?))", encoded)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		keep[id] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	live := make([]string, 0, len(ids))
	for _, id := range ids {
		if keep[id] {
			live = append(live, id)
		}
	}
	return live, nil
}

func encodeReviewIDs(ids []string) (string, error) {
	if len(ids) == 0 {
		return "[]", nil
	}
	encoded, err := json.Marshal(ids)
	return string(encoded), err
}

// InactiveRoots lists the roots of a scope that a cleanup archived or superseded.
func (s *Store) InactiveRoots(ctx context.Context, scope string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT m.root_id FROM managed_entries m JOIN entries e ON e.root_id=m.root_id AND e.current=1 WHERE e.scope=? AND m.state<>'active'", scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roots := map[string]bool{}
	for rows.Next() {
		var root string
		if err = rows.Scan(&root); err != nil {
			return nil, err
		}
		roots[root] = true
	}
	return roots, rows.Err()
}

// reviewItemMatches counts what one record matched, per tool and entrance.
func reviewItemMatches(ctx context.Context, q dbQuerier, scope, id string) ([]EntranceStat, error) {
	out := []EntranceStat{}
	rows, err := q.QueryContext(ctx, `SELECT coalesce(json_extract(h.detail,'$.tool'),''),coalesce(json_extract(h.detail,'$.outcome'),''),
  coalesce(CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.entrance') END,''),count(*),count(DISTINCT h.session)
  FROM hook_runs h, json_each(CASE WHEN json_valid(h.detail) THEN json_extract(h.detail,'$.candidate_ids') ELSE '[]' END) m
  WHERE h.result='experience_probe' AND h.scope=? AND CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.id') ELSE m.value END=? GROUP BY 1,2,3 ORDER BY 4 DESC LIMIT 20`, scope, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e EntranceStat
		if err = rows.Scan(&e.Tool, &e.Outcome, &e.Entrance, &e.Count, &e.Sessions); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// reviewHitSessions bounds the sessions a review is offered for one record.
// Whole sessions are read, so the newest are enough when they agree.
const reviewHitSessions = 5

// reviewItemSessions lists the newest sessions whose calls matched a record,
// newest first. A row without a session, a replay for doctor, is left out:
// there is nothing for a review to read.
func reviewItemSessions(ctx context.Context, q dbQuerier, scope, id string) ([]string, error) {
	out := []string{}
	rows, err := q.QueryContext(ctx, `SELECT h.session FROM hook_runs h, json_each(CASE WHEN json_valid(h.detail) THEN json_extract(h.detail,'$.candidate_ids') ELSE '[]' END) m
  WHERE h.result='experience_probe' AND h.scope=? AND h.session<>'' AND CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.id') ELSE m.value END=?
  GROUP BY h.session ORDER BY max(h.id) DESC LIMIT ?`, scope, id, reviewHitSessions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var session string
		if err = rows.Scan(&session); err != nil {
			return nil, err
		}
		out = append(out, session)
	}
	return out, rows.Err()
}

// reviewItemLoggedCalls counts the logged calls that matched a record, the
// hits whose tool and session the probe log still shows.
func reviewItemLoggedCalls(ctx context.Context, q dbQuerier, scope, id string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(DISTINCT h.id) FROM hook_runs h, json_each(CASE WHEN json_valid(h.detail) THEN json_extract(h.detail,'$.candidate_ids') ELSE '[]' END) m
  WHERE h.result='experience_probe' AND h.scope=? AND CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.id') ELSE m.value END=?`, scope, id).Scan(&n)
	return n, err
}

// reviewItemChanges is what the review wrote when it moved a record to
// shadow. A revision keeps the root, so the decision is found by it.
func reviewItemChanges(ctx context.Context, q dbQuerier, root string) (string, error) {
	var raw string
	err := q.QueryRowContext(ctx, "SELECT decision_json FROM review_decisions WHERE verdict=? AND recall_state=? AND entry_id IN (SELECT id FROM entries WHERE root_id=?) ORDER BY id DESC LIMIT 1", ReviewRecall, RecallShadow, root).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var d struct {
		Changes string `json:"changes"`
	}
	return d.Changes, json.Unmarshal([]byte(raw), &d)
}

type ReviewBatch struct {
	Code       string       `json:"code"`
	Scope      string       `json:"scope"`
	Round      int          `json:"round"`
	LeaseUntil string       `json:"lease_until"`
	Complete   bool         `json:"complete"`
	Items      []ReviewItem `json:"items"`
	Procedure  string       `json:"procedure"`
}

// ReviewProcedure is what a review window follows. It is returned with every
// batch, so the window needs no other instruction to do the work.
const ReviewProcedure = `对这一批里的每条记录按顺序做，全部做完后调用一次 memory_cleanup(action="review_submit") 交回。
1. 读记录、证据定位和 future_decision。按 created_at 找回当时那次会话，看它是怎么产生的。
2. 来源是真的吗？写清哪条外部证据支持事实和适用范围。
3. 结论从代码推得出来吗？不看记录，只读代码，试着得出同样的结论。限时做；没找到依据就判 unverified，不算通过也不算淘汰。
4. 它会改变动作吗？写清下次知道的模型会改变哪个检查、选择或结论。写不出来就判 silent。
5. 只对判 recall 的记录设计召回规则：真实场景里该提醒的那次工具调用做 hit，同一个工具上相似但不该提醒的一次做 miss。找不到精准入口词就判 silent，不要硬凑宽词。一次 recall 就放行：默认记录从此可以提醒。只有规则容易误触发、或它的适用范围拿不准时，才把这条判定的 shadow 填 true：记录先只记命中不打断，等下一次复审核对了它的命中再放行。已经在影子里的记录不再需要 shadow。
6. recall_status 为 shadow（影子）的记录只在记命中、不打断，这一次判的是它的命中落在该提醒的调用上没有。先别看 matches：它是按工具和入口词的汇总，顺着入口词去看，看到的只是规则自己的说法。先盲读会话。这条记录的 sessions 是它命中过的会话，从最新的读起，至少读三个，结论不一致再往下读；用宿主的读会话工具通读，回答三个问题：changes 说这条经验会改变哪个判断；这个判断在这个会话里出现没有；出现时模型是怎么判的。判断没出现，或出现了模型也判对了、用户没有纠正，这个会话不需要提醒。出现了、模型判错了或被用户纠正了，才需要。把每个会话的结论写下来，再看 matches 核对次数和工具。读过的会话都需要提醒，才判 recall 让它转正；有不需要的，是规则找到的话题不是需要，改规则后判 recall，或判 unverified。sessions 为空而 hits_without_detail 为 0，是还没有命中；hits_without_detail 大于 0 的命中是旧版本记下却没留明细的，或已随日志轮出，读不到。这两种都判 unverified，等新的命中；宿主没有读会话的工具、会话已删或读不完，也判 unverified，并写明缺什么。
宁漏勿扰。不调用 memory_experience_record 或 memory_reference_record，不改代码，不写文件。读代码用读文件工具，读某几行用它的 offset 和 limit。命令只用单条只读命令：wc、sha256sum、grep、rg、cat、head、tail。awk、python、管道、重定向、变量、cd 都会被直接拒绝，复审不等用户批准，所以不要用；确实只有它们才能核实的，判 unverified 并写明缺什么。
本批交回后再调用一次 memory_cleanup(action="review_claim") 领下一批，直到 complete 为 true；提前结束时调用 memory_cleanup(action="review_release")。
领取码和批次只以 review_claim 的返回为准；review_submit 被拒绝时按它给出的原因处理，不换码重试。`

// ClaimReviewBatch returns the records of a claim. Once every record of the
// current batch has a decision, the claim takes the next batch from the queue,
// up to reviewWindowEntries records per claim.
//
// Without a code the call joins the review that is open for this project,
// which is how the window of an on-demand review claims: the permission hook
// has just opened the claim for it. When nothing is open, the call starts a
// review if the queue is free.
func (s *Store) ClaimReviewBatch(ctx context.Context, scope, code string) (ReviewBatch, error) {
	out := ReviewBatch{Code: code, Scope: scope, Items: []ReviewItem{}, Procedure: ReviewProcedure}
	if code == "" {
		active, err := s.ActiveReviewClaim(ctx, scope)
		if err != nil {
			return out, err
		}
		if active == nil {
			issued, _, err := s.IssueReviewClaim(ctx, "", scope)
			if err != nil {
				return out, err
			}
			active = &issued
		}
		if active.Code == "" {
			return out, errors.New("nothing is waiting for a review in this project")
		}
		out.Code, code = active.Code, active.Code
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	// The tool call carries no session: redeem without binding. This renews
	// the lease and re-issues a claim that ran out or was released, with the
	// batch its window was working on.
	if ok, refusal, er := redeemReviewCode(ctx, tx, "", scope, "", code, now); er != nil {
		return out, er
	} else if !ok {
		if refusal == "" {
			refusal = "the code was not redeemed"
		}
		return out, errors.New(refusal)
	}
	out.LeaseUntil = now.Add(reviewLease).Format(time.RFC3339)
	var encoded string
	err = tx.QueryRowContext(ctx, "SELECT entry_ids,round FROM review_claims WHERE code=? AND scope=?", code, scope).Scan(&encoded, &out.Round)
	if err != nil {
		return out, err
	}
	var ids []string
	if err = json.Unmarshal([]byte(encoded), &ids); err != nil {
		return out, err
	}
	// A record archived or superseded since the claim was issued leaves the
	// claim here: nothing can be decided about it, and kept in the claim it
	// would hold the review open for a decision that never comes.
	live, err := reviewLive(ctx, tx, ids)
	if err != nil {
		return out, err
	}
	if len(live) != len(ids) {
		ids = live
		if encoded, err = encodeReviewIDs(ids); err != nil {
			return out, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE review_claims SET entry_ids=? WHERE code=?", encoded, code); err != nil {
			return out, err
		}
	}
	var decided int
	if err = tx.QueryRowContext(ctx, "SELECT count(DISTINCT entry_id) FROM review_decisions WHERE claim_code=? AND entry_id IN (SELECT value FROM json_each(?))", code, encoded).Scan(&decided); err != nil {
		return out, err
	}
	if decided >= len(ids) {
		var taken int
		if err = tx.QueryRowContext(ctx, "SELECT count(DISTINCT entry_id) FROM review_decisions WHERE claim_code=?", code).Scan(&taken); err != nil {
			return out, err
		}
		ids = nil
		if taken < reviewWindowEntries {
			ids, err = reviewQueue(ctx, tx, scope, code, now.Unix(), min(reviewBatchSize, reviewWindowEntries-taken))
			if err != nil {
				return out, err
			}
		}
		out.Complete = len(ids) == 0
		out.Round++
		if ids == nil {
			ids = []string{}
		}
		next, _ := json.Marshal(ids)
		if _, err = tx.ExecContext(ctx, "UPDATE review_claims SET entry_ids=?,round=round+1 WHERE code=?", string(next), code); err != nil {
			return out, err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE review_claims SET expires=? WHERE code=?", now.Add(reviewLease).Unix(), code); err != nil {
		return out, err
	}
	for _, id := range ids {
		e, er := scanEntry(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM entries WHERE id=?", id))
		if er != nil {
			return out, er
		}
		if er = loadGovernance(ctx, tx, &e); er != nil {
			return out, er
		}
		item := ReviewItem{ID: e.ID, Title: e.Title, RecallState: e.RecallState, RecallStatus: RecallStateName(e.RecallState), RecallHits: e.RecallHits, CreatedAt: e.CreatedAt}
		if e.Profile != nil {
			if x := e.Profile.Experience; x != nil {
				item.Experience = visibleExperience(x)
			}
			if a := e.Profile.Admission; a != nil {
				item.FutureDecision = a.FutureDecision
			}
		}
		item.Cues = entryCues(e)
		if item.Matches, er = reviewItemMatches(ctx, tx, scope, e.ID); er != nil {
			return out, er
		}
		if item.Sessions, er = reviewItemSessions(ctx, tx, scope, e.ID); er != nil {
			return out, er
		}
		if item.Changes, er = reviewItemChanges(ctx, tx, e.RootID); er != nil {
			return out, er
		}
		logged, er := reviewItemLoggedCalls(ctx, tx, scope, e.ID)
		if er != nil {
			return out, er
		}
		// A row can show one record twice, once per cue, so calls are counted,
		// not rows; the counter never counts a call twice for one record.
		if item.HitsWithoutDetail = e.RecallHits - logged; item.HitsWithoutDetail < 0 {
			item.HitsWithoutDetail = 0
		}
		out.Items = append(out.Items, item)
	}
	return out, tx.Commit()
}

type ReviewEvidence struct {
	Reference string `json:"reference" jsonschema:"Locator of the evidence: a commit, a record ID, a message ID, a document."`
	Supports  string `json:"supports" jsonschema:"What this evidence establishes."`
	Scope     string `json:"scope,omitempty" jsonschema:"Object, environment or time it was observed under; keep the qualifiers it actually had."`
}

type ReviewSource struct {
	SessionID string `json:"session_id,omitempty" jsonschema:"Session where it happened, when the host has one. The full text stays in the host."`
	MessageID string `json:"message_id,omitempty" jsonschema:"Message ID inside that session."`
}

type ReviewDecision struct {
	EntryID      string           `json:"entry_id" jsonschema:"Current ID of a record in this claim's batch."`
	Verdict      string           `json:"verdict" jsonschema:"recall: worth interrupting for, with cues and samples; one verdict admits the record unless shadow is set. silent: not worth interrupting for; the record stays readable. unverified: cannot be decided now; the record stays pending."`
	Evidence     []ReviewEvidence `json:"evidence,omitempty" jsonschema:"Required for recall: which external evidence supports the fact and its scope."`
	NonDerivable string           `json:"non_derivable,omitempty" jsonschema:"Required for recall: which part could not have been derived from the code at the time."`
	Changes      string           `json:"changes,omitempty" jsonschema:"Required for recall: which check, choice or conclusion should change once this is known. silent needs a reason here or in non_derivable."`
	SessionRef   *ReviewSource    `json:"session_ref,omitempty" jsonschema:"Where it happened. Optional; only the IDs are stored."`
	Cues         []ExperienceCue  `json:"cues,omitempty" jsonschema:"Required for recall: the recall rules, each with hit and miss samples. They replace the record's cues."`
	// Shadow keeps a pending record matching without interrupting until a
	// second review has read what it matched. It is the review's call for a
	// cue that is easily misfired or whose scope is ambiguous; the default
	// admits after one verdict.
	Shadow bool `json:"shadow,omitempty" jsonschema:"Optional, default false. Set true only when the cue is easily misfired or its scope is ambiguous: the record then runs as a shadow, matched and counted without interrupting, until a second review admits it. A record that already shadows is admitted either way."`
}

type ReviewOutcome struct {
	EntryID      string `json:"entry_id"`
	RecallState  int    `json:"recall_state"`
	RecallStatus string `json:"recall_status"`
}

type ReviewSubmitResult struct {
	Code     string          `json:"code"`
	Scope    string          `json:"scope"`
	Outcomes []ReviewOutcome `json:"outcomes"`
	// Remaining is the number of records still waiting in this project.
	Remaining int    `json:"remaining"`
	Notice    string `json:"notice"`
}

// CueSampleVerifier replays a cue's samples through the tool rules of a
// project. checked is false when the rules could not be read; the server
// wires in the implementation, which lives with the probe. It must not touch
// the store: it runs while SubmitReview holds the only connection.
type CueSampleVerifier func(ctx context.Context, scope, root string, cues []ExperienceCue) (issues []string, checked bool, err error)

// reviewProjectRoot is the directory bound to a scope. It is read before a
// review opens its transaction, never inside it.
func (s *Store) reviewProjectRoot(ctx context.Context, scope string) (string, error) {
	bindings, err := s.HookBindings(ctx)
	if err != nil {
		return "", err
	}
	root := ""
	for _, b := range bindings {
		if b.Scope == scope && len(b.Path) > len(root) {
			root = b.Path
		}
	}
	return root, nil
}

// reviewDecision checks the shape of one decision. at names it in messages,
// for example decisions[2].
func (v *recordValidation) reviewDecision(at string, in ReviewDecision) {
	v.shortText(at+".entry_id", in.EntryID, 64)
	switch in.Verdict {
	case ReviewRecall, ReviewSilent, ReviewUnverified:
	default:
		v.add(at+".verdict", "must be recall, silent or unverified")
		return
	}
	for i, e := range in.Evidence {
		row := fmt.Sprintf(at+".evidence[%d]", i)
		v.shortText(row+".reference", e.Reference, 240)
		v.shortText(row+".supports", e.Supports, 240)
		v.optionalText(row+".scope", e.Scope, 240)
	}
	v.optionalText(at+".non_derivable", in.NonDerivable, 480)
	v.optionalText(at+".changes", in.Changes, 480)
	if r := in.SessionRef; r != nil {
		v.optionalText(at+".session_ref.session_id", r.SessionID, 200)
		v.optionalText(at+".session_ref.message_id", r.MessageID, 200)
	}
	if in.Verdict == ReviewUnverified {
		return
	}
	if in.Verdict == ReviewRecall {
		v.shortText(at+".non_derivable", in.NonDerivable, 480)
		v.shortText(at+".changes", in.Changes, 480)
		if len(in.Evidence) == 0 {
			v.add(at+".evidence", "recall needs the external evidence that supports the fact")
		}
		if len(in.Cues) == 0 {
			v.add(at+".cues", "recall needs at least one cue with samples")
		}
		for i, c := range in.Cues {
			if c.Samples == nil || c.Samples.Hit == nil || c.Samples.Miss == nil {
				v.add(fmt.Sprintf(at+".cues[%d].samples", i), "recall needs both a hit and a miss sample")
				continue
			}
			if c.Samples.Hit.ToolName != c.Samples.Miss.ToolName {
				v.add(fmt.Sprintf(at+".cues[%d].samples.miss.tool_name", i), "must use the same tool as the hit sample; a cue that fires on the tool name alone is too wide")
			}
		}
	} else if strings.TrimSpace(in.NonDerivable) == "" && strings.TrimSpace(in.Changes) == "" {
		v.add(at+".changes", "silent needs its reason: why is this not worth interrupting for?")
	}
}

// reviewErr reports rejected decisions. Nothing is stored when it is non-nil.
func (v *recordValidation) reviewErr() error {
	if len(v.issues) == 0 && v.omitted == 0 {
		return nil
	}
	more := ""
	if v.omitted > 0 {
		more = fmt.Sprintf("\n%d additional issues omitted", v.omitted)
	}
	return fmt.Errorf("invalid review (%d issues, no decision stored):\n- %s%s", len(v.issues)+v.omitted, strings.Join(v.issues, "\n- "), more)
}

// SubmitReview stores the decisions of one batch and applies them. Every
// decision is checked before anything is stored, so a rejected submission
// changes nothing:
//
//   - silent: the record stops being recalled. Its reason is kept.
//   - unverified: nothing changes; the decision is kept and counts as a deferral.
//   - recall: the cues replace the record's cues, their samples must fire the
//     cue and not fire on the miss, and the record is admitted at once: one
//     verdict is the default. A pending record is admitted as reminded: it
//     matches and quotes its fact once per association, but never blocks a
//     call, so a fresh admission interrupts nobody. A pending record moves to
//     shadow only when the decision itself asks for it, because the cue is
//     easily misfired or its scope is ambiguous; a record that already
//     shadows is admitted as reminded either way, so even a second review's
//     admission never starts interruptions. A legacy record that already
//     interrupts is admitted as approved as well: its hits are known.
//
// A submission that arrives after the claim's lease ran out is still stored
// when no other review is under way: a window may have waited for an approval
// or for its model, and the records went back to the queue to nobody. The
// claim is taken up again under its code and the notice says so. A record
// another review decided since is left to that review and named in the
// rejection.
func (s *Store) SubmitReview(ctx context.Context, scope, code string, decisions []ReviewDecision) (ReviewSubmitResult, error) {
	out := ReviewSubmitResult{Code: code, Scope: scope, Outcomes: []ReviewOutcome{}}
	if len(decisions) == 0 || len(decisions) > reviewBatchSize {
		return out, errors.New("decisions needs 1..5 decisions, one per record of the batch")
	}
	// The store has one connection. Read what the sample check needs before
	// the transaction takes it.
	root, err := s.reviewProjectRoot(ctx, scope)
	if err != nil {
		return out, err
	}
	if root == "" {
		return out, errors.New("the project is not bound to a directory, so the tool rules of its cues cannot be checked")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if err = expireReviewClaims(ctx, tx, now.Unix()); err != nil {
		return out, err
	}
	var encoded, state string
	var leaseEnd int64
	err = tx.QueryRowContext(ctx, "SELECT entry_ids,state,expires FROM review_claims WHERE code=? AND scope=?", code, scope).Scan(&encoded, &state, &leaseEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return out, errors.New(unknownReviewCode(ctx, tx, scope, code))
	}
	if err != nil {
		return out, err
	}
	late := ""
	conflicts := map[string]string{}
	if state != reviewIssued && state != reviewRedeemed {
		// The lease ran out, or the window released the claim, and the records
		// went back to the queue. When no other review took them the work is
		// still worth what it says: the claim is taken up again under its code.
		if holding, er := reviewUnderWay(ctx, tx, scope, code); er != nil {
			return out, er
		} else if holding {
			return out, errors.New(claimEnded(state, leaseEnd) + " and another review window holds the project's queue; these records were returned to the queue, do not submit for this code again")
		}
		if err = releaseUntakenClaims(ctx, tx, scope, code); err != nil {
			return out, err
		}
		if conflicts, err = decisionsElsewhere(ctx, tx, scope, code, encoded, time.Unix(leaseEnd, 0)); err != nil {
			return out, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE review_claims SET state=? WHERE code=?", reviewRedeemed, code); err != nil {
			return out, err
		}
		ended := claimEnded(state, leaseEnd)
		late = strings.ToUpper(ended[:1]) + ended[1:] + " and no other review took these records, so the submission was accepted. "
	}
	var ids []string
	if err = json.Unmarshal([]byte(encoded), &ids); err != nil {
		return out, err
	}
	batch := map[string]bool{}
	for _, id := range ids {
		batch[id] = true
	}
	seen := map[string]bool{}
	issues := recordValidation{}
	// replayVerdict marks a same-verdict retry of a decision this claim
	// already stored: the outcome is replayed, nothing is written again.
	const replayVerdict = "\x00replay"
	type change struct {
		entry   Entry
		xp      *Experience
		verdict string
		state   int
		encoded string
	}
	changes := []change{}
	// A retry of a decision this claim already stored is idempotent: the same
	// verdict lands as the outcome it first produced and nothing is written
	// again. A different verdict for a record this claim already decided is a
	// conflict and rejected, so a re-run can never overwrite the first call.
	decidedByClaim := map[string]string{}
	if rows, er := tx.QueryContext(ctx, "SELECT entry_id,verdict FROM review_decisions WHERE claim_code=?", code); er != nil {
		return out, er
	} else {
		for rows.Next() {
			var id, verdict string
			if er = rows.Scan(&id, &verdict); er != nil {
				rows.Close()
				return out, er
			}
			decidedByClaim[id] = verdict
		}
		if er = rows.Err(); er != nil {
			rows.Close()
			return out, er
		}
		rows.Close()
	}
	for i := range decisions {
		in := decisions[i]
		at := fmt.Sprintf("decisions[%d]", i)
		v := recordValidation{}
		v.reviewDecision(at, in)
		issues.issues = append(issues.issues, v.issues...)
		if !batch[in.EntryID] || seen[in.EntryID] {
			issues.add(at+".entry_id", "must name a record of the current batch, at most once")
			continue
		}
		seen[in.EntryID] = true
		if other := conflicts[in.EntryID]; other != "" {
			issues.add(at+".entry_id", fmt.Sprintf("names %s, which another review (code %s) decided after this code's claim ended; leave it out", in.EntryID, other))
			continue
		}
		// The retry rule: one claim, one verdict per record. A same-verdict
		// retry replays the stored outcome; a different verdict is refused.
		raw, _ := json.Marshal(in)
		if prior, ok := decidedByClaim[in.EntryID]; ok {
			if prior != in.Verdict {
				issues.add(at+".entry_id", fmt.Sprintf("was decided %s by this claim; a resubmission may repeat that verdict but not change it", prior))
				continue
			}
			changes = append(changes, change{entry: Entry{ID: in.EntryID}, verdict: replayVerdict, state: 0, encoded: string(raw)})
			continue
		}
		if in.Verdict == ReviewUnverified {
			// The decision must see the observation progress it judged, so a
			// retry can replay and a hitless re-offer is told apart: the row
			// carries the record's current hit count.
			var hits int
			if er := tx.QueryRowContext(ctx, "SELECT recall_hits FROM entries WHERE id=?", in.EntryID).Scan(&hits); er != nil {
				return out, er
			}
			changes = append(changes, change{verdict: ReviewUnverified, entry: Entry{ID: in.EntryID, RecallHits: hits}, encoded: string(raw)})
			continue
		}
		e, er := scanEntry(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM entries WHERE id=? AND current=1", in.EntryID))
		if er != nil {
			return out, er
		}
		if er = loadGovernance(ctx, tx, &e); er != nil {
			return out, er
		}
		if e.Profile == nil || e.Profile.Experience == nil {
			issues.add(fmt.Sprintf("decisions[%d].entry_id", i), "is not a compact experience")
			continue
		}
		c := change{entry: e, verdict: in.Verdict, state: RecallSilent}
		if in.Verdict == ReviewRecall {
			x := *e.Profile.Experience
			x.Cues = append([]ExperienceCue(nil), in.Cues...)
			var cv recordValidation
			cv.cues("experience", x.Cues, x.Evidence, false, 1)
			if err := cv.err(); err != nil {
				issues.add(fmt.Sprintf("decisions[%d].cues", i), strings.Join(strings.Split(err.Error(), "\n"), " "))
				continue
			}
			if err := validateExperience(&x); err != nil {
				issues.add(fmt.Sprintf("decisions[%d].cues", i), strings.Join(strings.Split(err.Error(), "\n"), " "))
				continue
			}
			if s.VerifyCueSamples != nil {
				problems, checked, err := s.VerifyCueSamples(ctx, scope, root, x.Cues)
				if err != nil {
					return out, err
				}
				if !checked {
					issues.add(fmt.Sprintf("decisions[%d].cues", i), "samples could not be checked: the project's tool rules are unreadable or the project is not bound")
					continue
				}
				for _, problem := range problems {
					issues.add(fmt.Sprintf("decisions[%d].cues", i), problem)
				}
				if len(problems) > 0 {
					continue
				}
			} else {
				issues.add(fmt.Sprintf("decisions[%d].cues", i), "samples cannot be checked in this process")
				continue
			}
			// One review admits by default. Shadow is what the review asks for
			// when the cue is easily misfired or its scope is ambiguous: the
			// record then matches, is counted and interrupts nobody until a
			// second review reads what it matched. A record that never
			// interrupted — pending or shadow — is admitted as reminded: it
			// matches and quotes its fact once per association, but never
			// blocks a call, and the second review's admission of a shadow is
			// soft the same way. A record that already interrupts (approved or
			// legacy) keeps its verdict as approved: its hits are known.
			switch {
			case e.RecallState == RecallPending && in.Shadow:
				c.state = RecallShadow
			case e.RecallState == RecallPending, e.RecallState == RecallShadow:
				c.state = RecallReminded
			default:
				c.state = RecallApproved
			}
			c.xp = &x
		}
		c.encoded = string(raw)
		changes = append(changes, c)
	}
	if err := issues.reviewErr(); err != nil {
		return out, err
	}
	for _, c := range changes {
		state := c.entry.RecallState
		if c.verdict == replayVerdict {
			// A same-verdict retry reports the outcome the first call produced;
			// the record and its decision row are untouched.
			if err = tx.QueryRowContext(ctx, "SELECT recall_state FROM entries WHERE id=?", c.entry.ID).Scan(&state); err != nil {
				return out, err
			}
			out.Outcomes = append(out.Outcomes, ReviewOutcome{EntryID: c.entry.ID, RecallState: state, RecallStatus: RecallStateName(state)})
			continue
		}
		if c.verdict == ReviewUnverified {
			if err = tx.QueryRowContext(ctx, "SELECT recall_state FROM entries WHERE id=?", c.entry.ID).Scan(&state); err != nil {
				return out, err
			}
		} else {
			state = c.state
			if c.xp != nil {
				c.entry.Profile.Experience = c.xp
				profile, _ := json.Marshal(c.entry.Profile)
				if _, err = tx.ExecContext(ctx, "UPDATE entry_profiles SET profile_json=? WHERE entry_id=?", string(profile), c.entry.ID); err != nil {
					return out, err
				}
				if err = indexRecallEntry(ctx, tx, c.entry); err != nil {
					return out, err
				}
			}
			if _, err = tx.ExecContext(ctx, "UPDATE entries SET recall_state=? WHERE id=?", state, c.entry.ID); err != nil {
				return out, err
			}
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO review_decisions(scope,entry_id,claim_code,verdict,decision_json,recall_state,recall_hits,created_at)VALUES(?,?,?,?,?,?,?,?)",
			scope, c.entry.ID, code, c.verdict, c.encoded, state, c.entry.RecallHits, now.Format(time.RFC3339Nano)); err != nil {
			return out, err
		}
		out.Outcomes = append(out.Outcomes, ReviewOutcome{EntryID: c.entry.ID, RecallState: state, RecallStatus: RecallStateName(state)})
	}
	if _, err = tx.ExecContext(ctx, "UPDATE review_claims SET expires=? WHERE code=?", now.Add(reviewLease).Unix(), code); err != nil {
		return out, err
	}
	if out.Remaining, err = reviewQueueSize(ctx, tx, scope, now.Unix()); err != nil {
		return out, err
	}
	out.Notice = late + "Decisions are stored. Call review_claim again for the next batch, or review_release when done."
	return out, tx.Commit()
}

// decisionsElsewhere lists, for the records of a claim, the other claims that
// decided one of them since a moment: a late submission for such a record
// would overwrite that review.
func decisionsElsewhere(ctx context.Context, q reviewQuerier, scope, code, encoded string, since time.Time) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT entry_id,claim_code,created_at FROM review_decisions WHERE scope=? AND claim_code<>? AND entry_id IN (SELECT value FROM json_each(?))", scope, code, encoded)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, claim, at string
		if err = rows.Scan(&id, &claim, &at); err != nil {
			return nil, err
		}
		if t, er := time.Parse(time.RFC3339Nano, at); er != nil || t.Before(since) {
			continue
		}
		out[id] = claim
	}
	return out, rows.Err()
}

// RecallStats is what a review reads to judge a shadow record and what an
// owner reads to see how often experiences interrupt.
type RecallStats struct {
	Scope    string `json:"scope"`
	Pending  int    `json:"pending"`
	Shadow   int    `json:"shadow"`
	Admitted int    `json:"admitted"`
	// Reminded counts fresh admissions: they match and remind once per
	// association without ever interrupting.
	Reminded       int `json:"reminded"`
	Silent         int `json:"silent"`
	LegacyWithHits int `json:"legacy_with_hits"`
	// Inactive counts records a cleanup archived or superseded that carry a
	// recall state or hits. Nobody reviews them and they are in none of the
	// other counts.
	Inactive     int                `json:"inactive"`
	ActiveClaim  *ReviewClaim       `json:"active_claim,omitempty"`
	Records      []RecallStatRecord `json:"records"`
	Entrances    []EntranceStat     `json:"entrances"`
	HardBlockCap int                `json:"hard_block_cap"`
	// HistoryCounted says recall_hits include what the library stored before
	// the counter existed.
	HistoryCounted bool `json:"history_counted"`
}

type RecallStatRecord struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	RecallState  int    `json:"recall_state"`
	RecallStatus string `json:"recall_status"`
	Hits         int    `json:"hits"`
	Blocks       int    `json:"blocks"`
	BlockSession int    `json:"block_sessions"`
}

type EntranceStat struct {
	RecordID string `json:"id"`
	CueID    string `json:"cue_id"`
	Entrance string `json:"entrance"`
	Tool     string `json:"tool"`
	Outcome  string `json:"outcome"`
	Count    int    `json:"count"`
	Sessions int    `json:"sessions"`
}

// RecallStats counts wake-up matches from entries and from the probe log. The
// log keeps only its newest rows, so entrance counts cover a bounded past.
func (s *Store) RecallStats(ctx context.Context, scope string) (RecallStats, error) {
	out := RecallStats{Scope: scope, Records: []RecallStatRecord{}, Entrances: []EntranceStat{}, HardBlockCap: HardBlockSessionCap}
	if err := s.db.QueryRowContext(ctx, "SELECT version>=1 FROM recall_protocol WHERE id=1").Scan(&out.HistoryCounted); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	for _, c := range []struct {
		state int
		name  *int
	}{{RecallPending, &out.Pending}, {RecallShadow, &out.Shadow}, {RecallApproved, &out.Admitted}, {RecallReminded, &out.Reminded}, {RecallSilent, &out.Silent}} {
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM entries WHERE scope=? AND current=1"+reviewIsActive+" AND recall_state=?", scope, c.state).Scan(c.name); err != nil {
			return out, err
		}
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM entries WHERE scope=? AND current=1"+reviewIsActive+" AND recall_state=0 AND recall_hits>0", scope).Scan(&out.LegacyWithHits); err != nil {
		return out, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM entries WHERE scope=? AND current=1 AND kind='case' AND (recall_state<>0 OR recall_hits>0) AND EXISTS (SELECT 1 FROM managed_entries m WHERE m.root_id=entries.root_id AND m.state<>'active')", scope).Scan(&out.Inactive); err != nil {
		return out, err
	}
	claim, err := s.ActiveReviewClaim(ctx, scope)
	if err != nil {
		return out, err
	}
	out.ActiveClaim = claim
	rows, err := s.db.QueryContext(ctx, `SELECT id,title,recall_state,recall_hits,
  (SELECT count(*) FROM experience_challenges c, json_each(CASE WHEN json_valid(c.ids_json) THEN c.ids_json ELSE '[]' END) m
    WHERE c.scope=entries.scope AND CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.id') ELSE m.value END=entries.id),
  (SELECT count(DISTINCT c.session) FROM experience_challenges c, json_each(CASE WHEN json_valid(c.ids_json) THEN c.ids_json ELSE '[]' END) m
    WHERE c.scope=entries.scope AND CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.id') ELSE m.value END=entries.id)
  FROM entries WHERE entries.scope=? AND entries.current=1`+reviewIsActive+` AND entries.kind='case' AND (entries.recall_state<>0 OR entries.recall_hits>0) ORDER BY entries.recall_state, entries.recall_hits DESC, entries.write_order LIMIT 200`, scope)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var r RecallStatRecord
		if err = rows.Scan(&r.ID, &r.Title, &r.RecallState, &r.Hits, &r.Blocks, &r.BlockSession); err != nil {
			rows.Close()
			return out, err
		}
		r.RecallStatus = RecallStateName(r.RecallState)
		out.Records = append(out.Records, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT coalesce(CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.id') ELSE m.value END,''),coalesce(CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.cue_id') END,''),
  coalesce(CASE WHEN json_valid(m.value) THEN json_extract(m.value,'$.entrance') END,''),coalesce(json_extract(h.detail,'$.tool'),''),coalesce(json_extract(h.detail,'$.outcome'),''),
  count(*),count(DISTINCT h.session)
  FROM hook_runs h, json_each(CASE WHEN json_valid(h.detail) THEN json_extract(h.detail,'$.candidate_ids') ELSE '[]' END) m
  WHERE h.result='experience_probe' AND h.scope=? GROUP BY 1,2,3,4,5 ORDER BY 6 DESC LIMIT 200`, scope)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var e EntranceStat
		if err = rows.Scan(&e.RecordID, &e.CueID, &e.Entrance, &e.Tool, &e.Outcome, &e.Count, &e.Sessions); err != nil {
			return out, err
		}
		out.Entrances = append(out.Entrances, e)
	}
	return out, rows.Err()
}
