package hooks

import (
	"context"
	"regexp"
	"strings"
)

// The permission event lets a recall review window work without asking the
// user for every memory call. ZCode runs it before the permission prompt and
// takes {"decision":"approve"} as the answer; the event carries the session,
// which an MCP tool call does not, so it is also where a window is bound to
// the claim it redeems. A host mode that approves a review window's calls
// without asking never emits the event: there the window is bound by its
// opening message instead, on UserPromptSubmit, and this hook only shapes
// what it may do.

// permission answers one permission request. It approves only what the store
// recognizes as a review window's work. Inside a review window everything
// else is refused with the reason: a window never waits for the user, and the
// model changes course when it is told why. Outside a review window the
// answer is silence, so the host asks the user as usual. An error is also
// silence: a fault in this check can never widen access.
func (r Runtime) permission(ctx context.Context, e Event, scope string) (map[string]any, error) {
	tool, _ := r.memoryTool(e.Tool)
	approve, err := r.Store.ReviewPermission(ctx, r.host(), scope, e.Session, e.Tool, tool, e.Input)
	if err != nil {
		return map[string]any{}, nil
	}
	if approve {
		_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "review_allowed", e.Tool)
		return map[string]any{"decision": "approve", "reason": "recall review window"}, nil
	}
	if bound, er := r.Store.ReviewSessionBound(ctx, r.host(), scope, e.Session); er != nil || !bound {
		return map[string]any{}, nil
	}
	_ = r.Store.HookLog(ctx, e.Name, scope, e.Session, "review_refused", e.Tool)
	return map[string]any{"decision": "block", "reason": reviewRefusal(e.Tool, tool)}, nil
}

// reviewRefusal tells a review window why a call was not made and what to do
// instead. The client hands the reason to the model as the result of the
// call.
func reviewRefusal(tool, memoryTool string) string {
	switch {
	case memoryTool == "memory_experience_record" || memoryTool == "memory_reference_record":
		return "复审窗口不写记录：判定通过 memory_cleanup 的 review_submit 交回。"
	case tool == "CreateSession":
		return "复审窗口不再开新窗口：同一项目同一时间只有一个复审。"
	case tool == "Bash":
		return "复审窗口不执行这条命令，也不会等用户批准。读某一行或某几行用读文件工具（offset、limit）；数行数、算校验和用 wc、sha256sum；查找用 grep 或 rg。awk、python、管道、重定向、变量都不要用；确实只有它们才能核实的，判 unverified 并写明缺什么。"
	}
	return "复审窗口只做复审：领取、交回、读记忆、读文件和搜索。其它操作不做，也不等用户批准。"
}

// memoryTool maps a host tool name onto this service's bare tool name. Host
// canonical names may normalize '-' to '_', as in lookupToolMatcher.
func (r Runtime) memoryTool(tool string) (string, bool) {
	for _, name := range []string{r.serverName(), strings.ReplaceAll(r.serverName(), "-", "_")} {
		if prefix := "mcp__" + name + "__"; strings.HasPrefix(tool, prefix) {
			return strings.TrimPrefix(tool, prefix), true
		}
	}
	return "", false
}

// permissionToolMatcher names what the permission hook may see: the window
// opener, this service's tools, and the shell and file-writing tools a review
// window might reach for. The matcher is only a filter; what is approved or
// refused is decided per request, and outside a review window the hook says
// nothing.
func permissionToolMatcher(server string) string {
	escaped := regexp.QuoteMeta(server)
	normalized := regexp.QuoteMeta(strings.ReplaceAll(server, "-", "_"))
	return "^(CreateSession|Bash|Write|Edit|mcp__(" + escaped + "|" + normalized + ")__memory_(bootstrap|experience_lookup|search|read|cleanup|experience_record|reference_record))$"
}
