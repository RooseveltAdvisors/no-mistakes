package steps

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// The provenance check is never green while a finding someone declined earlier
// on the branch still stands. A decline ends when a review of changed code says
// the problem is gone. This tries every kind of finding, step, answer and
// reviewer reply, with the expected answer worked out from that rule.
func TestStandingDeclinesEndOnlyWhenTheReviewConfirmsEachOne(t *testing.T) {
	t.Parallel()
	sctx := newTestContextWithDBRecords(t, nil, t.TempDir(), "", "", config.Commands{})
	sctx.Config.RerunResume = true
	const declinedHead, changedHead = "553c2077aacd644c59e3cda4e51ef02556859dc2", "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	decide := func(step types.StepName, findings string, selected ...string) *db.StepRound {
		t.Helper()
		run, err := sctx.DB.InsertRun(sctx.Repo.ID, sctx.Run.Branch, declinedHead, "")
		if err != nil {
			t.Fatal(err)
		}
		result, err := sctx.DB.InsertStepResult(run.ID, step)
		if err != nil {
			t.Fatal(err)
		}
		round, err := sctx.DB.InsertStepRound(result.ID, 1, "initial", &findings, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(selected) == 0 {
			err = sctx.DB.SetStepRoundDeclined(round.ID)
		} else {
			ids := fmt.Sprintf("[%q]", selected[0])
			err = sctx.DB.SetStepRoundSelection(round.ID, &ids, db.RoundSelectionSourceUser)
		}
		if err != nil {
			t.Fatal(err)
		}
		return round
	}

	cases := 0
	for _, step := range append(types.AllSteps(), types.CustomGateStepName(types.StepReview, "licenses")) {
		// These read the earlier decision and are told not to raise it again.
		// Every other step measures the delivered commit without it.
		told := step == types.StepReview || step == types.StepTest || step == types.StepDocument || step == types.StepLint
		for _, severity := range []string{"error", "warning", "info"} {
			for _, action := range []string{types.ActionAskUser, types.ActionAutoFix, types.ActionNoOp} {
				for _, firstFixed := range []bool{true, false} {
					cases++
					sctx.Run.Branch = fmt.Sprintf("fix/readme-%d", cases)
					findings := fmt.Sprintf(`{"findings":[{"id":"%[1]s-1","severity":"error","action":"auto-fix","description":"the build badge links to a removed workflow"},{"id":"%[1]s-2","severity":%[2]q,"action":%[3]q,"description":"the page has two top-level headings"}]}`, step, severity, action)
					var selected []string
					if firstFixed {
						selected = []string{string(step) + "-1"}
					}
					decide(step, findings, selected...)
					var standing []string
					if told && !firstFixed {
						standing = append(standing, "badge")
					}
					if told && (severity != "info" || action == types.ActionAskUser) {
						standing = append(standing, "headings")
					}
					for _, target := range []string{declinedHead, changedHead} {
						settlement := standingDeclines(sctx, target)
						if len(settlement.pending) != len(standing) {
							t.Fatalf("%s %s/%s, first fixed %v: pending %+v, want %v", step, severity, action, firstFixed, settlement.pending, standing)
						}
						for named := range 1 << len(standing) {
							for _, reason := range []string{"the line was rewritten", " "} {
								var resolved []types.WithdrawnFinding
								for i := range standing {
									if named&(1<<i) != 0 {
										resolved = append(resolved, types.WithdrawnFinding{ID: settlement.pending[i].ID, Reason: reason})
									}
								}
								allConfirmed := named == 1<<len(standing)-1 && reason != " " && target == changedHead
								if got := settlement.standing(resolved); (got == "") != (len(standing) == 0 || allConfirmed) {
									t.Errorf("%s %s/%s, first fixed %v, reviewed %s, resolved %+v: standing = %q with %v declined", step, severity, action, firstFixed, target, resolved, got, standing)
								}
							}
						}
					}
				}
			}
		}
	}

	refused := func(what string) {
		t.Helper()
		if got := standingDeclines(sctx, changedHead).standing([]types.WithdrawnFinding{{ID: "declined-1", Reason: "the line was rewritten"}}); got == "" {
			t.Errorf("%s: settled", what)
		}
	}
	const oneFinding = `{"findings":[{"id":"review-1","severity":"warning","description":"the page has two top-level headings"}]}`
	sctx.Run.Branch = "fix/readme-unreadable"
	unreadable := "review-1"
	if err := sctx.DB.SetStepRoundSelection(decide(types.StepReview, oneFinding).ID, &unreadable, db.RoundSelectionSourceUser); err != nil {
		t.Fatal(err)
	}
	refused("a recorded answer that cannot be read")
	sctx.Run.Branch = "fix/readme-long-history"
	for range maxStandingDeclineRounds + 1 {
		decide(types.StepReview, `{"findings":[{"id":"review-1","severity":"info","action":"no-op","description":"the page is short"}]}`)
	}
	refused("more answers than are read")
	sctx.DB.Close()
	refused("a store that cannot be read")
}

// The reviewer can end a decline only if it is shown the finding and may name
// it, and a run that records no provenance keeps the review it had.
func TestReviewStep_AsksAboutStandingDeclinesOnlyWhenRecording(t *testing.T) {
	t.Parallel()
	dir, baseSHA, headSHA := setupGitRepo(t)
	review := func(recording bool) (prompt string, schema json.RawMessage) {
		ag := newStaticReviewAgent(cleanReviewJSON)
		sctx := newTestContextWithDBRecords(t, ag, dir, baseSHA, headSHA, config.Commands{})
		sctx.Config.RerunResume = recording
		earlier, err := sctx.DB.InsertRun(sctx.Repo.ID, sctx.Run.Branch, baseSHA, baseSHA)
		if err != nil {
			t.Fatal(err)
		}
		result, err := sctx.DB.InsertStepResult(earlier.ID, types.StepReview)
		if err != nil {
			t.Fatal(err)
		}
		findings := declinedDedupFindings
		round, err := sctx.DB.InsertStepRound(result.ID, 1, "initial", &findings, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		if err := sctx.DB.SetStepRoundDeclined(round.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := (&ReviewStep{}).Execute(sctx); err != nil {
			t.Fatal(err)
		}
		return lastReviewPrompt(t, ag), ag.calls[len(ag.calls)-1].JSONSchema
	}
	prompt, schema := review(true)
	var declared struct {
		Properties map[string]json.RawMessage
	}
	if err := json.Unmarshal(schema, &declared); err != nil {
		t.Fatal(err)
	}
	if _, ok := declared.Properties["resolved_declines"]; !ok {
		t.Errorf("the reviewer cannot answer in resolved_declines: %s", schema)
	}
	_, section, found := strings.Cut(prompt, "to settle in resolved_declines:")
	if !found || !strings.Contains(section, `"id":"declined-1"`) || !strings.Contains(section, "dedup checks only the last event") {
		t.Errorf("the reviewer is not shown the declined finding:\n%s", prompt)
	}
	prompt, schema = review(false)
	if strings.Contains(prompt, "resolved_declines") || strings.Contains(string(schema), "resolved_declines") {
		t.Errorf("a run that records no provenance is asked to settle declines")
	}
}
