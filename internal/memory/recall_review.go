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
  decision_json TEXT NOT NULL,recall_state INTEGER NOT NULL,created_at TEXT NOT NULL);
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
	return err
}

// countStoredHistory runs once per library, the first time a program with a
// recall counter opens it. It records that it ran, so the history is never
// counted twice and a hook pays one read from then on.
func (s *Store) countStoredHistory() error {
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

const reviewIsExperience = ` AND needs_review=0 AND EXISTS (SELECT 1 FROM entry_profiles p WHERE p.entry_id=entries.id AND json_type(p.profile_json,'$.experience')='object')`

// reviewIsActive keeps archived and superseded records out of a review: they
// never interrupt, so a verdict on them changes nothing. A root without a
// governance row is active.
const reviewIsActive = ` AND NOT EXISTS (SELECT 1 FROM managed_entries m WHERE m.root_id=entries.root_id AND m.state<>'active')`

// Only experiences wait for a review. Agreements are confirmed by an owner and
// keep interrupting; records whose evidence moved are not reviewable here.
const reviewLegacyNoisy = ` FROM entries WHERE current=1` + reviewIsActive + ` AND scope=? AND kind='case' AND recall_state=0 AND recall_hits>0` + reviewIsExperience
const reviewPending = ` FROM entries WHERE current=1` + reviewIsActive + ` AND scope=? AND kind='case' AND recall_state=1` + reviewIsExperience
const reviewShadow = ` FROM entries WHERE current=1` + reviewIsActive + ` AND scope=? AND kind='case' AND recall_state=2` + reviewIsExperience

// reviewDeferredOrder puts a record that was deferred reviewDeferralLimit
// times or more behind the others of its class. A shadow record with no hit
// yet is deferred, so it waits for evidence instead of blocking the queue.
var reviewDeferredOrder = fmt.Sprintf(` ORDER BY (SELECT count(*) FROM review_decisions d WHERE d.entry_id=entries.id AND d.verdict='%s')>=%d, write_order, id`, ReviewUnverified, reviewDeferralLimit)

// reviewClasses lists what a review may claim, most urgent first: legacy
// records that still interrupt, noisiest first; pending records in write
// order; shadow records, which wait for a second verdict.
var reviewClasses = []struct{ from, order string }{
	{reviewLegacyNoisy, " ORDER BY recall_hits DESC, write_order, id"},
	{reviewPending, reviewDeferredOrder},
	{reviewShadow, reviewDeferredOrder},
}

// reviewQueue lists the records a review may claim, best first, at most limit
// of them. Records an unexpired claim holds, and those this claim already
// decided, are left out.
func reviewQueue(ctx context.Context, q dbQuerier, scope, claim string, now int64, limit int) ([]string, error) {
	decided := ` AND id NOT IN (SELECT entry_id FROM review_decisions WHERE claim_code=?)`
	ids := []string{}
	for _, class := range reviewClasses {
		rows, err := q.QueryContext(ctx, "SELECT id"+class.from+reviewNotLeased+decided+class.order+" LIMIT ?", scope, now, claim, limit-len(ids))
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
	if ok, er := redeemReviewCode(ctx, tx, host, scope, session, code, now); er != nil || !ok {
		return false, er
	}
	return true, tx.Commit()
}

// redeemReviewCode makes a claim usable and hands it to a session, inside the
// caller's transaction:
//
//   - an issued claim, or the claim this session already holds, is renewed;
//   - a claim that ran out or was released is issued again under its code when
//     nothing else holds the queue, so a code quoted in an older session still
//     opens a review;
//   - a claim another session holds is left alone.
//
// An empty session redeems without binding, for the tool call itself, which
// arrives without a session: the permission hook binds the session just before.
func redeemReviewCode(ctx context.Context, q reviewQuerier, host, scope, session, code string, now time.Time) (bool, error) {
	if code == "" {
		return false, nil
	}
	if err := expireReviewClaims(ctx, q, now.Unix()); err != nil {
		return false, err
	}
	var state, bound string
	err := q.QueryRowContext(ctx, "SELECT state,session FROM review_claims WHERE code=? AND scope=?", code, scope).Scan(&state, &bound)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch {
	case state == reviewIssued && bound == "", state == reviewRedeemed && (bound == "" || bound == session || session == ""):
	case state == reviewExpired || state == reviewReleased:
		var active int
		if err = q.QueryRowContext(ctx, "SELECT count(*) FROM review_claims WHERE scope=? AND state IN ('issued','redeemed')", scope).Scan(&active); err != nil || active > 0 {
			return false, err
		}
		// Records this code already judged stay out: they keep their place in
		// the queue for the next code.
		ids, er := reviewQueue(ctx, q, scope, code, now.Unix(), reviewBatchSize)
		if er != nil || len(ids) == 0 {
			return false, er
		}
		encoded, _ := json.Marshal(ids)
		if _, err = q.ExecContext(ctx, "UPDATE review_claims SET entry_ids=?,session='',round=1,created_at=? WHERE code=?", string(encoded), now.Format(time.RFC3339Nano), code); err != nil {
			return false, err
		}
	default:
		return false, nil
	}
	// A tool call arrives with neither session nor host: it keeps both as the
	// permission hook left them.
	_, err = q.ExecContext(ctx, `UPDATE review_claims SET state=?,session=CASE WHEN ?='' THEN session ELSE ? END,
  host=CASE WHEN ?='' THEN host ELSE ? END,expires=? WHERE code=?`,
		reviewRedeemed, session, session, host, host, now.Add(reviewLease).Unix(), code)
	return err == nil, err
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
	ok, err := redeemReviewCode(ctx, tx, host, scope, session, code, time.Now().UTC())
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
		return s.RenewReviewSession(ctx, host, scope, session)
	case memoryTool == "memory_bootstrap" || memoryTool == "memory_experience_lookup" || memoryTool == "memory_search" || memoryTool == "memory_read":
		return s.RenewReviewSession(ctx, host, scope, session)
	}
	return false, nil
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
	// Matches are the tool calls the record matched so far, from the probe
	// log, which keeps only its newest rows.
	Matches []EntranceStat `json:"matches"`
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
5. 只对判 recall 的记录设计召回规则：真实场景里该提醒的那次工具调用做 hit，同一个工具上相似但不该提醒的一次做 miss。找不到精准入口词就判 silent，不要硬凑宽词。
6. recall_status 为 shadow（影子）的记录只在记命中、不打断：看 matches 里它命中过哪些调用。命中都落在该提醒的调用上，才再判 recall 让它转正；还没有命中，或命中在不该提醒的调用上，就判 unverified 等下一次，或者改规则后判 recall。
宁漏勿扰。不调用 memory_experience_record 或 memory_reference_record，不改代码，不写文件。读代码用读文件工具，读某几行用它的 offset 和 limit。命令只用单条只读命令：wc、sha256sum、grep、rg、cat、head、tail。awk、python、管道、重定向、变量、cd 都会被直接拒绝，复审不等用户批准，所以不要用；确实只有它们才能核实的，判 unverified 并写明缺什么。
本批交回后再调用一次 memory_cleanup(action="review_claim") 领下一批，直到 complete 为 true；提前结束时调用 memory_cleanup(action="review_release")。`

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
	// the lease and re-issues a claim that ran out or was released.
	if ok, er := redeemReviewCode(ctx, tx, "", scope, "", code, now); er != nil {
		return out, er
	} else if !ok {
		return out, errors.New("review code is unknown, held by another review window, names a project other than this one, or nothing is waiting; a session start issues a new code when records are waiting")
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
	Verdict      string           `json:"verdict" jsonschema:"recall: worth interrupting for, with cues and samples. silent: not worth interrupting for; the record stays readable. unverified: cannot be decided now; the record stays pending."`
	Evidence     []ReviewEvidence `json:"evidence,omitempty" jsonschema:"Required for recall: which external evidence supports the fact and its scope."`
	NonDerivable string           `json:"non_derivable,omitempty" jsonschema:"Required for recall: which part could not have been derived from the code at the time."`
	Changes      string           `json:"changes,omitempty" jsonschema:"Required for recall: which check, choice or conclusion should change once this is known. silent needs a reason here or in non_derivable."`
	SessionRef   *ReviewSource    `json:"session_ref,omitempty" jsonschema:"Where it happened. Optional; only the IDs are stored."`
	Cues         []ExperienceCue  `json:"cues,omitempty" jsonschema:"Required for recall: the recall rules, each with hit and miss samples. They replace the record's cues."`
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
//     cue and not fire on the miss, and the record moves pending -> shadow,
//     or shadow -> approved. A legacy record that already interrupts goes
//     straight to approved: its hits are known.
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
	var encoded string
	err = tx.QueryRowContext(ctx, "SELECT entry_ids FROM review_claims WHERE code=? AND scope=? AND state IN ('issued','redeemed') AND expires>?", code, scope, now.Unix()).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return out, errors.New("review code is unknown, expired, released or belongs to another project")
	}
	if err != nil {
		return out, err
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
	type change struct {
		entry   Entry
		xp      *Experience
		verdict string
		state   int
		encoded string
	}
	changes := []change{}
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
		raw, _ := json.Marshal(in)
		if in.Verdict == ReviewUnverified {
			changes = append(changes, change{verdict: ReviewUnverified, entry: Entry{ID: in.EntryID}, encoded: string(raw)})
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
			switch e.RecallState {
			case RecallPending:
				c.state = RecallShadow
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
		if _, err = tx.ExecContext(ctx, "INSERT INTO review_decisions(scope,entry_id,claim_code,verdict,decision_json,recall_state,created_at)VALUES(?,?,?,?,?,?,?)",
			scope, c.entry.ID, code, c.verdict, c.encoded, state, now.Format(time.RFC3339Nano)); err != nil {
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
	out.Notice = "Decisions are stored. Call review_claim again for the next batch, or review_release when done."
	return out, tx.Commit()
}

// RecallStats is what a review reads to judge a shadow record and what an
// owner reads to see how often experiences interrupt.
type RecallStats struct {
	Scope          string `json:"scope"`
	Pending        int    `json:"pending"`
	Shadow         int    `json:"shadow"`
	Admitted       int    `json:"admitted"`
	Silent         int    `json:"silent"`
	LegacyWithHits int    `json:"legacy_with_hits"`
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
	}{{RecallPending, &out.Pending}, {RecallShadow, &out.Shadow}, {RecallApproved, &out.Admitted}, {RecallSilent, &out.Silent}} {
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
