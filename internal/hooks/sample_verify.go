package hooks

import (
	"context"
	"fmt"

	"github.com/vaxjaz/memory-mcp/internal/matching"
	"github.com/vaxjaz/memory-mcp/internal/memory"
)

// VerifyCueSamples replays the hit and miss sample of every cue through the
// rule, extraction and evaluation a live tool call goes through. It is the
// implementation behind memory.CueSampleVerifier. dir is the data directory
// that holds tool-probes.json; root is the bound directory of the project
// the scope names.
//
// checked is false when the rules or the project directory cannot be read;
// the caller then rejects the decision instead of guessing. It opens no
// database: it runs while the caller holds the store's only connection.
func VerifyCueSamples(ctx context.Context, dir, scope, root string, cues []memory.ExperienceCue) ([]string, bool, error) {
	config, err := loadProbeConfig(dir)
	if err != nil || root == "" {
		return nil, false, err
	}
	var issues []string
	for _, cue := range cues {
		if cue.Samples == nil || cue.Samples.Hit == nil || cue.Samples.Miss == nil {
			return nil, false, nil
		}
		for _, side := range []struct {
			name   string
			sample *memory.CueSample
			wants  bool
		}{{"hit", cue.Samples.Hit, true}, {"miss", cue.Samples.Miss, false}} {
			// A sample carries no session, so no fact is observed for it.
			e := Event{Tool: side.sample.ToolName, Input: side.sample.ToolInput, CWD: root}
			e.normalize()
			at := fmt.Sprintf("cue %q %s sample", cue.ID, side.name)
			rule, registered := config.ruleFor(scope, e.Tool)
			switch {
			case !registered:
				issues = append(issues, at+": tool is not registered in tool-probes.json")
				continue
			case !rule.active():
				issues = append(issues, at+": tool is disabled in tool-probes.json")
				continue
			case rule.inspectionOnly():
				issues = append(issues, at+": tool maps no scanned field in tool-probes.json")
				continue
			}
			input, _ := rule.extract(e, root)
			if len(input.Texts) == 0 {
				issues = append(issues, at+": tool_input holds no text the tool rule scans; write the call as the tool receives it")
				continue
			}
			holder := memory.Entry{Profile: &memory.Profile{Experience: &memory.Experience{Cues: []memory.ExperienceCue{cue}}}}
			checks, err := memory.ExplainCue(holder, cue.ID, input)
			if err != nil {
				return nil, true, err
			}
			fired, unknown := false, false
			for _, check := range checks {
				switch check.Outcome {
				case matching.True.String():
					fired = true
				case "unknown":
					unknown = true
				}
			}
			switch {
			case side.wants && fired, !side.wants && !fired && !unknown:
			case unknown:
				issues = append(issues, at+": the rule depends on a fact observed from an earlier tool result; a sample cannot show one, so such a rule cannot be verified")
			case side.wants:
				issues = append(issues, at+": does not fire the cue; the entrance must appear in a field the tool rule scans")
			default:
				issues = append(issues, at+": fires the cue; narrow the entrance or add a condition so the miss stays silent")
			}
		}
	}
	return issues, true, nil
}
