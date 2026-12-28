package steps

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// maxStandingDeclineRounds is far above any real branch; a longer history is
// refused rather than read in part.
const maxStandingDeclineRounds = 500

// declineSettlement holds what a review pass must settle before its run may be
// certified: the findings people declined in earlier runs on this branch. Those
// runs' decisions tell every agent step not to raise the findings again, so a
// clean pass alone no longer shows that their problems are gone. The zero value
// is a run that records no provenance; it changes nothing.
type declineSettlement struct {
	recording bool
	// blocked names a reason that no answer from the reviewer can lift.
	blocked string
	pending []Finding
}

// standingDeclines loads the declined findings this review must settle. It
// covers the steps an agent answers after reading earlier decisions. The rest,
// CI and repository gates included, measure the delivered commit again without
// them.
func standingDeclines(sctx *pipeline.StepContext, target string) declineSettlement {
	if sctx.Config == nil || !sctx.Config.RerunResume || sctx.DB == nil || sctx.EvalReplay {
		return declineSettlement{}
	}
	settlement := declineSettlement{recording: true}
	entries, truncated, err := sctx.DB.GetBranchDecisionRounds(sctx.Repo.ID, sctx.Run.Branch, sctx.Run.ID, maxStandingDeclineRounds)
	switch {
	case err != nil:
		settlement.blocked = "the earlier decisions on this branch cannot be read"
	case truncated:
		settlement.blocked = "this branch has more recorded decisions than can be read"
	}
	earlierFixes := branchEarlierFixes(entries, sctx.DB)
	seen := map[string]bool{}
	for _, entry := range entries {
		switch entry.StepName {
		case types.StepReview, types.StepTest, types.StepDocument, types.StepLint:
		default:
			continue
		}
		fixes, readable := earlierFixes[entry.Round]
		declined, err := declinedFindings(entry.Round, fixes)
		held, heldErr := sctx.DB.RunHeldCommit(entry.RunID, target)
		if !readable || err != nil || heldErr != nil {
			settlement.blocked = fmt.Sprintf("a decision recorded by an earlier %s step cannot be read", entry.StepName)
			continue
		}
		for _, item := range declined {
			// Anything milder never stops a run, so leaving it was no override.
			if !hasBlockingFindings([]Finding{item}) && item.ActionOrDefault() != types.ActionAskUser {
				continue
			}
			// Code that run already had cannot be the change that fixed its finding.
			if held {
				settlement.blocked = "a finding was declined in a run that already held this commit"
			}
			key := pipeline.FindingDecisionKey(item)
			if seen[key] {
				continue
			}
			seen[key] = true
			item.ID = fmt.Sprintf("declined-%d", len(settlement.pending)+1)
			settlement.pending = append(settlement.pending, item)
		}
	}
	return settlement
}

func (d declineSettlement) promptSection() string {
	if len(d.pending) == 0 {
		return ""
	}
	encoded, err := types.MarshalFindingsJSON(types.Findings{Items: d.pending})
	if err != nil {
		return ""
	}
	var lines []string
	for _, line := range renderRoundFindingLines(encoded) {
		lines = append(lines, "  - "+line)
	}
	return renderDecisionSection(
		"Findings declined in earlier runs on this branch, to settle in resolved_declines:",
		"The user left each of these unfixed. For each one, check whether the target commit still has the problem, and list its id in resolved_declines only when the code has since been changed so that the problem is gone, with a reason naming that change. "+
			"A decline is not a fix. Leave out every finding whose code is unchanged, that still holds in any part, that you think was wrong to begin with, or that you cannot settle by reading the code. "+
			"This record is separate from findings: do not raise these again there.\n\n",
		lines,
		"",
	)
}

func (d declineSettlement) schema(base json.RawMessage) json.RawMessage {
	if len(d.pending) == 0 {
		return base
	}
	property := `"resolved_declines":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"reason":{"type":"string"}},"required":["id","reason"]},"description":"Findings declined in earlier runs whose problem a later code change removed. One you omit still stands."},`
	return json.RawMessage(strings.Replace(string(base), `"tested":`, property+`"tested":`, 1))
}

// standing says why an earlier declined finding still counts after the review's
// answer, or returns "" when none does.
func (d declineSettlement) standing(resolved []types.WithdrawnFinding) string {
	if d.blocked != "" {
		return d.blocked
	}
	gone := map[string]bool{}
	for _, item := range resolved {
		if strings.TrimSpace(item.Reason) != "" {
			gone[strings.TrimSpace(item.ID)] = true
		}
	}
	for _, item := range d.pending {
		if !gone[item.ID] {
			return "the review did not confirm that this declined finding is gone: " + sanitizePromptText(item.Description)
		}
	}
	return ""
}

// settle records the reviewed commit when no earlier declined finding stands at
// it, and clears the record otherwise.
func (d declineSettlement) settle(sctx *pipeline.StepContext, target string, resolved []types.WithdrawnFinding) error {
	if !d.recording {
		return nil
	}
	for _, item := range resolved {
		sctx.Log(fmt.Sprintf("review reports %s gone: %s", sanitizePromptText(item.ID), sanitizePromptText(item.Reason)))
	}
	if reason := d.standing(resolved); reason != "" {
		sctx.Log("this commit cannot get a provenance check: " + reason)
		target = ""
	}
	return sctx.DB.SetRunDeclinesSettledHead(sctx.Run.ID, target)
}
