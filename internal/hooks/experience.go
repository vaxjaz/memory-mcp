package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/vaxjaz/memory-mcp/internal/matching"
	"github.com/vaxjaz/memory-mcp/internal/memory"
)

// probeSelection is what one tool event resolves to.
type probeSelection struct {
	Rule  probeRule
	Input *matching.Input
	// FromProject tells a rule written for this project from one that applies
	// to every project; only the former keeps a trace when nothing matched.
	FromProject bool
}

func (r Runtime) configuredInput(ctx context.Context, e Event, scope string) (probeSelection, error) {
	config, err := loadProbeConfig(r.Store.Dir)
	if err != nil {
		_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "probe_config_invalid", probeConfigName)
		return probeSelection{Input: &matching.Input{}}, nil
	}
	selection := probeSelection{Input: &matching.Input{}}
	rule, ok := config.ruleFor(scope, e.Tool)
	if !ok || !rule.active() {
		return selection, nil
	}
	selection.Rule = rule
	_, selection.FromProject = selectTool(config.Projects[scope], e.Tool)
	if rule.inspectionOnly() {
		err = r.logToolShape(ctx, e, scope, e.Input)
		return selection, err
	}
	if len(rule.Observe) > 0 {
		if err = r.startProbeFacts(ctx, e, scope, rule.Observe); err != nil {
			return selection, err
		}
	}
	// The binding root, not the session's current directory, is the project.
	root, err := r.Store.ExperienceProjectBinding(ctx, e.CWD, scope)
	if err != nil {
		return selection, err
	}
	input, report := rule.extract(e, root)
	report.Source = config.ruleSource(scope, e.Tool)
	// A skipped call leaves its reasons, never its values, so a silent cue
	// can be explained after the fact.
	if report.Outcome != "scanned" {
		if raw, er := json.Marshal(report); er == nil {
			_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "probe_skipped", string(raw))
		}
	}
	r.attachFacts(ctx, e, scope, config, input)
	selection.Input = input
	return selection, nil
}

func (r Runtime) probeMatches(ctx context.Context, e Event, scope string, input *matching.Input, rule probeRule) ([]memory.ExperienceMatch, []memory.ExperienceMatch, error) {
	var direct []memory.ExperienceMatch
	var err error
	if r.Diagnosis {
		direct, err = r.Store.MatchToolInputForDiagnosis(ctx, scope, input)
	} else {
		direct, err = r.Store.MatchToolInput(ctx, scope, input)
	}
	if err != nil || !rule.business() || e.Session == "" {
		return direct, direct, err
	}
	matches := direct
	for _, field := range input.Texts {
		observed, err := r.Store.ObservedBusinessMatches(ctx, r.host(), scope, e.Session, e.TurnID, field.Value)
		if err != nil {
			return nil, nil, err
		}
		matches = mergeExperienceMatches(matches, observed)
	}
	return direct, matches, nil
}

func (r Runtime) effectiveResultRule(ctx context.Context, e Event, scope string) (probeRule, bool) {
	config, err := loadProbeConfig(r.Store.Dir)
	if err != nil {
		_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "probe_config_invalid", probeConfigName)
		return probeRule{}, false
	}
	rule, ok := config.ruleFor(scope, e.Tool)
	return rule, ok && rule.active()
}

func (r Runtime) experience(ctx context.Context, e Event, scope string) (map[string]any, error) {
	empty := map[string]any{}
	switch e.Name {
	case "SessionStart":
		if err := r.Store.ExperienceEnsureContext(ctx, r.host(), scope, e.Session); err != nil {
			return empty, err
		}
		if e.Source == "compact" || e.Source == "clear" {
			if err := r.Store.ExperienceContextReset(ctx, r.host(), scope, e.Session, e.EventID); err != nil {
				return empty, err
			}
		}
		if err := r.Store.HookAdapterReceipt(ctx, r.host(), e.Name, scope, e.Session, e.TurnID); err != nil {
			return empty, err
		}
		banner := fmt.Sprintf("记忆经验；scope=%s；服务=%s。纠偏后先修当前工作；读错原文、漏看限定词、错解范围等本次误解跳过写入。有证据改变以后同类情形的具体判断时，用 memory_experience_record 提交反例或有来源的业务事实（两形态二选一，限定写进事实本身）并附 admission；若返回 needs_comparison（同项目存在可比旧经验，本次零写入），按响应内 resolution_template 填 action 与 difference，用同一草案和同一 request_id 附 resolution 复调；可自主 memory_experience_lookup。当前规范先行，历史经验只提出待验证疑点。工具明确命中索引且正文未交付时主动查询；正文交付后仅新关联给短事实或反例，同关联静默。召回的历史经验到手后：联系用户原始目标与本步作用对象；它提示的区别会改变本步答案吗？会，则核对当前观察实际针对的对象、环境或版本——支持、反驳还是不足以判断；证据足够即继续，影响交付而证据不足时核查缺口或收窄断言。无原文采集、每轮提醒、异步写入或 Stop 整理。", scope, r.serverName())
		if reminder := r.reviewReminder(ctx, e, scope); reminder != "" {
			banner += "\n\n" + reminder
		}
		return contextOutput(e.Name, banner), nil
	case "UserPromptSubmit":
		if err := r.bindReviewWindow(ctx, e, scope); err != nil {
			return empty, err
		}
		if err := r.Store.ExperienceStartTurn(ctx, r.host(), scope, e.Session, e.TurnID, e.EventID); err != nil {
			return empty, err
		}
		if err := r.Store.HookAdapterReceipt(ctx, r.host(), e.Name, scope, e.Session, e.TurnID); err != nil {
			return empty, err
		}
		if m, err := r.Store.Maintenance(ctx, scope); err == nil && m.Due {
			if err = r.Store.MarkMaintenanceNotified(ctx, scope); err != nil {
				return empty, err
			}
			return contextOutput(e.Name, "本项目已到记忆清洗检查点。完成当前任务后可 inspect/preview，展示具体变化，经用户确认再 apply；本提醒不启动额外整理，不要求当前任务等待。"), nil
		}
		return empty, nil
	case "PreToolUse":
		enabled, err := r.Store.ExperienceTrialEnabled(ctx, scope)
		if err != nil {
			return empty, err
		}
		if !enabled {
			return empty, nil
		}
		if review, er := r.reviewWindow(ctx, e, scope); er != nil || review {
			return empty, er
		}
		if err := r.Store.ExperienceEnsureContext(ctx, r.host(), scope, e.Session); err != nil {
			return empty, err
		}
		if r.isLookup(e.Tool) {
			challenge, _ := e.Input["challenge_id"].(string)
			if provided, _ := e.Input["scope"].(string); provided != scope {
				return empty, nil
			}
			err := r.Store.BeginExperienceLookup(ctx, r.host(), scope, e.Session, e.CWD, e.ToolUseID, e.Tool, challenge)
			if err == nil {
				_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "lookup_call_bound", e.Tool)
			}
			return empty, err // fail-open; no context and never an experience gate
		}
		selection, err := r.configuredInput(ctx, e, scope)
		rule, input := selection.Rule, selection.Input
		business := rule.business()
		configured := selection.FromProject && !business && len(rule.Fields) > 0
		if err != nil {
			return empty, err
		}
		if len(input.Texts) == 0 {
			if configured {
				_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "custom_probe_no_clues", e.Tool)
			} else if business {
				_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "business_probe_no_clues", e.Tool)
			}
			return empty, nil
		}
		probe, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		_, matches, err := r.probeMatches(probe, e, scope, input, rule)
		if err != nil {
			return empty, err
		} // Run() fails open; never records completion.
		if len(matches) == 0 {
			if configured {
				_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "custom_probe_no_match", e.Tool)
			} else if business {
				_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "business_probe_no_match", e.Tool)
			}
			return empty, nil
		}
		start := time.Now()
		// Shadow records match so their hits can be counted. They are logged
		// and kept away from delivery until a second review admits them.
		live, shadow := []memory.ExperienceMatch{}, []memory.ExperienceMatch{}
		for _, m := range matches {
			if m.RecallState() == memory.RecallShadow {
				shadow = append(shadow, m)
			} else {
				live = append(live, m)
			}
		}
		hits, cancelHits := context.WithTimeout(ctx, 300*time.Millisecond)
		// Counting is best effort: a lost count changes an order, never a delivery.
		// The call is named so a retry under the same tool-use ID is not counted
		// twice; the identity row stores only the call ID and the matched record.
		_ = r.Store.RecordRecallHitsForCall(hits, e.ToolUseID, matches)
		cancelHits()
		if len(shadow) > 0 {
			// A shadow hit has a row of its own, also when an admitted record
			// matched the same call: the second review finds the sessions to
			// read through these rows, and the live trace below lists only
			// what went to delivery.
			info, _ := json.Marshal(map[string]any{"tool": e.Tool, "candidate_ids": shadow, "outcome": "shadow"})
			_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "experience_probe", string(info))
		}
		if len(live) == 0 {
			return empty, nil
		}
		deliver, cancelDeliver := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancelDeliver()
		challenge, err := r.Store.ChallengeExperience(deliver, r.host(), scope, e.Session, e.TurnID, e.CWD, live)
		if err != nil {
			return empty, err
		}
		// The trace lists every live record that matched, not only what is
		// delivered. Shadow matches are on the row above.
		detail := map[string]any{"tool": e.Tool, "candidate_ids": live, "outcome": challenge.Outcome, "probe_ms": time.Since(start).Milliseconds()}
		if challenge.ID != "" {
			detail["challenge_id"] = challenge.ID
		}
		info, _ := json.Marshal(detail)
		_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "experience_probe", string(info))
		if challenge.Outcome == memory.ChallengeBudgetExhausted {
			// The session spent its hard blocks. Name what matched without
			// stopping the call; each record is hinted once per session.
			ids := []string{}
			for _, m := range challenge.Matches {
				ids = append(ids, m.ID)
			}
			return contextOutput(e.Name, fmt.Sprintf("经验提醒：本次操作命中经验（%s）。本会话的硬提醒已达 %d 次上限，不再打断；与当前步骤有关时用 memory_read 读取。", strings.Join(ids, "、"), memory.HardBlockSessionCap)), nil
		}
		if challenge.Context != "" {
			out := contextOutput(e.Name, challenge.Context)
			out["_cue_emission"] = challenge.EmissionID
			return out, nil
		}
		// Only a query_required challenge blocks. A fresh admission
		// (reminded) and a new-association cue line both arrive through
		// challenge.Context above and never stop the call.
		if challenge.Outcome != memory.ChallengeQueryRequired {
			return empty, nil
		}
		reason := fmt.Sprintf("当前操作命中经验入口。请结合完整任务和当前疑问调用 %s.memory_experience_lookup(scope=%q, task=当前任务, questions=当前疑问, queries=自主检索式, challenge_id=%q)，再重试。", r.serverName(), scope, challenge.ID)
		return map[string]any{"decision": "block", "reason": reason}, nil

	case "PostToolUseFailure":
		if !r.isLookup(e.Tool) {
			enabled, err := r.Store.ExperienceTrialEnabled(ctx, scope)
			if err != nil || !enabled {
				return empty, err
			}
			// A failed business probe keeps one row of its own: tool and
			// session, never the command or the error body. It does not depend
			// on the project's Observe configuration, so the failure is
			// observable before anything is configured to watch. A retry of
			// the same call adds no second row.
			_ = r.Store.HookLogOnce(ctx, e.Name, scope, e.Session, "probe_failed_native", e.Tool, e.ToolUseID)
			rule, ok := r.effectiveResultRule(ctx, e, scope)
			if !ok {
				return empty, nil
			}
			return empty, r.finishProbeFacts(ctx, e, scope, rule.Observe)
		}
		// A failed lookup is one deduplicated row plus the release of the
		// challenge bound to that call. Neither stores the command, the error
		// body or anything of the conversation.
		_ = r.Store.HookLogOnce(ctx, e.Name, scope, e.Session, "lookup_failed_native", e.Tool, e.ToolUseID)
		return empty, r.Store.FailExperienceLookup(ctx, r.host(), scope, e.Session, e.ToolUseID)
	case "PostToolUse":
		if review, er := r.reviewWindow(ctx, e, scope); er != nil || review {
			return empty, er
		}
		if r.isLookup(e.Tool) {
			if e.Response == nil && !e.IsError && e.Error == nil {
				_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "lookup_result_missing", e.Tool)
				return empty, r.Store.FailExperienceLookup(ctx, r.host(), scope, e.Session, e.ToolUseID)
			}
			result, err := lookupResult(e)
			if err != nil {
				_ = r.Store.FailExperienceLookup(ctx, r.host(), scope, e.Session, e.ToolUseID)
				return empty, err
			}
			err = r.Store.ObserveExperienceLookup(ctx, r.host(), scope, e.Session, e.ToolUseID, e.Tool, result)
			if err != nil {
				_ = r.Store.FailExperienceLookup(ctx, r.host(), scope, e.Session, e.ToolUseID)
			} else {
				_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "lookup_result_observed", e.Tool)
			}
			return empty, err
		}
		enabled, err := r.Store.ExperienceTrialEnabled(ctx, scope)
		if err != nil || !enabled {
			return empty, err
		}
		rule, ok := r.effectiveResultRule(ctx, e, scope)
		if !ok {
			return empty, nil
		}
		if rule.inspectionOnly() {
			if result := probeResult(e); result != nil {
				return empty, r.logToolShape(ctx, e, scope, result)
			}
			return empty, nil
		}
		if err = r.finishProbeFacts(ctx, e, scope, rule.Observe); err != nil || !rule.business() {
			return empty, err
		}
		records := businessObservationRecords(e)
		if len(records) == 0 {
			return empty, nil
		}
		probe, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		// The source read has already occurred. Observe only; never fabricate a
		// denial, credit delivery, or inject an unsolicited case body.
		return empty, r.Store.ObserveBusinessRecords(probe, r.host(), scope, e.Session, e.TurnID, records)
	}
	return empty, nil
}

// reviewReminder leases the next review batch at a session start, so the
// reminder reaches a session that is already underway and costs no turn. A
// lease follows its review window's activity and runs out after fifteen
// minutes without it: a second session that starts meanwhile finds nothing to
// claim and says nothing. Compaction and clear re-run the event for a session
// that already started, so they remind nobody.
func (r Runtime) reviewReminder(ctx context.Context, e Event, scope string) string {
	if e.Source == "compact" || e.Source == "clear" {
		return ""
	}
	enabled, err := r.Store.ExperienceTrialEnabled(ctx, scope)
	if err != nil || !enabled {
		return ""
	}
	claim, waiting, err := r.Store.IssueReviewClaim(ctx, r.host(), scope)
	if err != nil || claim.Code == "" {
		return ""
	}
	return fmt.Sprintf("记忆复审：本项目有 %d 条经验等待复审，未经复审的新记录不会提醒。不要在当前任务里做；同一项目同一时间也只会有一个复审窗口：先用 ListSessions 找到 workspacePath 等于当前目录的会话，取它的 project，用它调用 CreateSession 新开一个独立窗口，首条消息原样填：\n%s", waiting, fmt.Sprintf(memory.ReviewOpening, claim.Code))
}

// reviewWindow reports whether the event comes from a review window holding an
// unexpired claim. Such a session is never woken: admitted cues must not block
// its reads, and nothing it does counts as a delivery. The same check extends
// the window's claim, so working keeps it alive.
func (r Runtime) reviewWindow(ctx context.Context, e Event, scope string) (bool, error) {
	return r.Store.ReviewSessionBound(ctx, r.host(), scope, e.Session)
}

// bindReviewWindow makes the session that submitted a review opening the
// window of the claim it names. The permission event used to be the only place
// a session was bound to a claim, and a host mode that approves a review
// window's calls without asking never emits it: there the lease could not see
// the window's work and ran out after every claim. The prompt event comes in
// every mode and carries the opening, so the window is bound before its first
// tool call and its reads keep the claim alive. A message that does not open
// with 记忆复审 binds nothing; an opening that binds nothing is logged with
// the reason, which holds no prompt text.
func (r Runtime) bindReviewWindow(ctx context.Context, e Event, scope string) error {
	if e.Prompt == "" {
		return nil
	}
	bound, refusal, err := r.Store.BindReviewWindow(ctx, r.host(), scope, e.Session, e.Prompt)
	if err != nil {
		return err
	}
	if bound {
		_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "review_window_bound", "")
	} else if refusal != "" {
		_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "review_window_unbound", refusal)
	}
	return nil
}

func (r Runtime) logToolShape(ctx context.Context, e Event, scope string, fields map[string]any) error {
	detail, _ := json.Marshal(map[string]any{"tool": e.Tool, "observed_fields": describeToolFields(fields)})
	return r.Store.HookLog(ctx, e.Name, scope, e.Session, "tool_field_shape", string(detail))
}

func mergeExperienceMatches(direct, observed []memory.ExperienceMatch) []memory.ExperienceMatch {
	out := make([]memory.ExperienceMatch, 0, len(direct)+len(observed))
	seen := map[[2]string]bool{}
	for _, group := range [][]memory.ExperienceMatch{direct, observed} {
		for _, match := range group {
			key := [2]string{match.ID, match.CueID}
			if !seen[key] {
				seen[key] = true
				out = append(out, match)
			}
		}
	}
	return out
}

// Only this configured service's lookup gets receipt hooks. Host canonical
// names may normalize '-' to '_'; neither pattern matches arbitrary MCP calls.
func lookupToolMatcher(name string) string {
	escaped := regexp.QuoteMeta(name)
	normalized := regexp.QuoteMeta(strings.ReplaceAll(name, "-", "_"))
	return "^mcp__(" + escaped + "|" + normalized + ")__memory_experience_lookup$"
}
func (r Runtime) isLookup(tool string) bool {
	return regexp.MustCompile(lookupToolMatcher(r.serverName())).MatchString(tool)
}
