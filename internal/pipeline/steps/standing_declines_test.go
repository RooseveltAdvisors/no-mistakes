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
	decideAt := func(head string, step types.StepName, findings string, selected ...string) (*db.Run, *db.StepResult, *db.StepRound) {
		t.Helper()
		run, err := sctx.DB.InsertRun(sctx.Repo.ID, sctx.Run.Branch, head, "")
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
		return run, result, round
	}
	decide := func(step types.StepName, findings string, selected ...string) *db.StepRound {
		t.Helper()
		_, _, round := decideAt(declinedHead, step, findings, selected...)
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
	// The pipeline commits its own fixes, so a run can hold the commit a finding
	// was declined at and still end, or have started, at another one.
	const otherHead = "0ddba11ecb7a4d2fb5a3e2d6c1f0987a6b5c4d3e"
	for i, held := range []struct {
		where, submitted string
		record           func(run *db.Run, step *db.StepResult) error
	}{
		{"submitted commit", declinedHead, func(run *db.Run, _ *db.StepResult) error { return sctx.DB.UpdateRunHeadSHA(run.ID, otherHead) }},
		{"final commit", otherHead, func(run *db.Run, _ *db.StepResult) error { return sctx.DB.UpdateRunHeadSHA(run.ID, declinedHead) }},
		{"approved commit", otherHead, func(run *db.Run, _ *db.StepResult) error {
			return sctx.DB.UpdateRunReviewApprovedHeadSHA(run.ID, declinedHead)
		}},
		{"pushed commit", otherHead, func(run *db.Run, _ *db.StepResult) error {
			if err := sctx.DB.UpdateRunPublication(run.ID, db.PushBinding{HeadSHA: declinedHead}); err != nil {
				return err
			}
			return sctx.DB.UpdateRunHeadSHA(run.ID, otherHead)
		}},
		{"reviewed commit", otherHead, func(_ *db.Run, step *db.StepResult) error {
			_, err := sctx.DB.InsertReviewStepRound(step.ID, 2, "auto_fix", nil, nil, declinedHead, 10)
			return err
		}},
		{"stamped commit", otherHead, func(_ *db.Run, step *db.StepResult) error {
			encoded, err := json.Marshal(db.ValidationStamp{HeadSHA: declinedHead})
			if err != nil {
				return err
			}
			stamp := string(encoded)
			return sctx.DB.SetStepValidationStamp(step.ID, &stamp)
		}},
	} {
		sctx.Run.Branch = fmt.Sprintf("fix/readme-moved-%d", i)
		run, step, _ := decideAt(held.submitted, types.StepReview, oneFinding)
		if err := held.record(run, step); err != nil {
			t.Fatal(err)
		}
		// A run that declined nothing must not lend its commits to the one that did.
		clean, err := sctx.DB.InsertRun(sctx.Repo.ID, sctx.Run.Branch, changedHead, "")
		if err != nil {
			t.Fatal(err)
		}
		review, err := sctx.DB.InsertStepResult(clean.ID, types.StepReview)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sctx.DB.InsertReviewStepRound(review.ID, 1, "initial", nil, nil, changedHead, 10); err != nil {
			t.Fatal(err)
		}
		confirmed := []types.WithdrawnFinding{{ID: "declined-1", Reason: "the line was rewritten"}}
		if got := standingDeclines(sctx, declinedHead).standing(confirmed); got == "" {
			t.Errorf("a finding declined in a run whose %s is the reviewed one: settled", held.where)
		}
		if got := standingDeclines(sctx, changedHead).standing(confirmed); got != "" {
			t.Errorf("a finding declined in a run whose %s is not the reviewed one: standing = %q", held.where, got)
		}
	}
	sctx.Run.Branch = "fix/readme-unreadable"
	unreadable := "review-1"
	if err := sctx.DB.SetStepRoundSelection(decide(types.StepReview, oneFinding).ID, &unreadable, db.RoundSelectionSourceUser); err != nil {
		t.Fatal(err)
	}
	refused("a recorded answer that cannot be read")
	sctx.Run.Branch = "fix/readme-unreadable-commit"
	cutOff := `{"HeadSHA":"` + declinedHead
	if err := sctx.DB.SetStepValidationStamp(decide(types.StepReview, oneFinding).StepResultID, &cutOff); err != nil {
		t.Fatal(err)
	}
	refused("a recorded commit that cannot be read")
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
