package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	deliveredHead = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	earlierHead   = "553c2077aacd644c59e3cda4e51ef02556859dc2"
)

// The published check states that every step and repository gate passed on the
// delivered commit, with nothing skipped or waived. So a clean record is the
// only one that qualifies: the test starts from it and tries every single
// departure, and every way its nine recorded commits can disagree.
func TestReadProvenanceAcceptsOnlyTheCleanRecord(t *testing.T) {
	database := openTestDB(t)
	repo, err := database.InsertRepo(t.TempDir(), "https://github.com/octocat/Hello-World.git", "main")
	if err != nil {
		t.Fatal(err)
	}
	otherRepo, err := database.InsertRepo(t.TempDir(), "https://github.com/octocat/Spoon-Knife.git", "main")
	if err != nil {
		t.Fatal(err)
	}
	// otherRuns inserts one run on each pairing of repository and branch.
	otherRuns := func(when string) map[string]string {
		rounds := map[string]string{}
		for _, repoID := range []string{repo.ID, otherRepo.ID} {
			for _, branch := range []string{"fix/readme-heading", "docs/readme-links"} {
				other, err := database.InsertRun(repoID, branch, deliveredHead, earlierHead)
				if err != nil {
					t.Fatal(err)
				}
				step, err := database.InsertStepResult(other.ID, types.StepDocument)
				if err != nil {
					t.Fatal(err)
				}
				round, err := database.InsertStepRound(step.ID, 1, "initial", nil, nil, 23)
				if err != nil {
					t.Fatal(err)
				}
				where := when + " run on the "
				if repoID != repo.ID {
					where += "other repository's "
				}
				rounds[where+branch] = round.ID
			}
		}
		return rounds
	}
	otherRounds := otherRuns("earlier")
	run, err := database.InsertRun(repo.ID, "fix/readme-heading", deliveredHead, earlierHead)
	if err != nil {
		t.Fatal(err)
	}
	maps.Copy(otherRounds, otherRuns("later"))
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.sql.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`UPDATE runs SET provenance_waived = 0, status = 'checks_passed', pr_url = 'https://github.com/octocat/Hello-World/pull/17',
		last_pushed_sha = head_sha, review_approved_head_sha = head_sha, ci_checks_head_sha = head_sha, declines_settled_head_sha = head_sha WHERE id = ?`, run.ID)
	gate := types.CustomGateStepName(types.StepRebase, "licenses")
	stamped := []types.StepName{types.StepReview, types.StepTest, types.StepDocument, gate}
	stamp := func(changes map[string]string) string {
		fields := map[string]string{"HeadSHA": deliveredHead, "Destination": "origin:github.com/octocat/hello-world", "BaseRef": "main",
			"BaseSHA": earlierHead, "TrustedConfigSHA": earlierHead, "ConfigDigest": "9f86d081884c7d65", "EvidenceDigest": "60303ae22b998861"}
		for field, value := range changes {
			fields[field] = value
		}
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	steps := append(types.AllSteps(), gate)
	for _, name := range steps {
		step, err := database.InsertStepResult(run.ID, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.CompleteStep(step.ID, 0, 23, ""); err != nil {
			t.Fatal(err)
		}
	}
	setStamp := func(name types.StepName, changes map[string]string) {
		t.Helper()
		exec(`UPDATE step_results SET validation_stamp = ? WHERE run_id = ? AND step_name = ?`, stamp(changes), run.ID, name)
	}
	for _, name := range stamped {
		setStamp(name, nil)
	}

	cases := 0
	// check applies one departure, reads the record, and takes the departure back.
	check := func(departure string, eligible bool, apply func()) {
		t.Helper()
		cases++
		exec("BEGIN")
		defer exec("ROLLBACK")
		apply()
		record, err := database.ReadProvenance(t.Context(), run.ID)
		if eligible && (err != nil || record.Head != deliveredHead || len(record.Steps) != len(stamped)) {
			t.Errorf("%s: record = %+v, %v", departure, record, err)
		}
		if !eligible && !errors.Is(err, ErrNoProvenance) {
			t.Errorf("%s: qualified (%v)", departure, err)
		}
	}
	check("clean record", true, func() {})

	setRun := func(column string, value any) {
		check(fmt.Sprintf("run %s = %v", column, value), false, func() { exec(`UPDATE runs SET `+column+` = ? WHERE id = ?`, value, run.ID) })
	}
	for _, status := range []types.RunStatus{types.RunPending, types.RunRunning, types.RunCompleted, types.RunFailed, types.RunCancelled, types.RunHandedOff, types.RunCIMonitorInterrupted} {
		setRun("status", status)
	}
	for _, waived := range []any{nil, 1} {
		setRun("provenance_waived", waived)
	}
	for _, column := range []string{"pr_url", "last_pushed_sha", "review_approved_head_sha", "ci_checks_head_sha", "declines_settled_head_sha"} {
		setRun(column, nil)
	}
	setRun("error", "daemon stopped")
	setRun("integration_destination", `{"remote":"upstream"}`)

	for _, name := range steps {
		setStep := func(column string, value any) {
			check(fmt.Sprintf("%s %s = %v", name, column, value), false, func() {
				exec(`UPDATE step_results SET `+column+` = ? WHERE run_id = ? AND step_name = ?`, value, run.ID, name)
			})
		}
		for _, status := range []types.StepStatus{types.StepStatusPending, types.StepStatusRunning, types.StepStatusAwaitingApproval, types.StepStatusFixing, types.StepStatusFixReview, types.StepStatusSkipped, types.StepStatusFailed} {
			setStep("status", status)
		}
		for _, code := range []any{nil, 1} {
			setStep("exit_code", code)
		}
		setStep("completed_at", nil)
		for _, column := range []string{"override_reason", "approval_reason", "skip_reason", "carried_from"} {
			setStep(column, "01HME4ZX9AVZ28AMFG19PEE43W")
		}
		// A gate the repository does not declare has no row to be missing.
		if name != gate {
			check(string(name)+" missing", false, func() {
				exec(`DELETE FROM step_results WHERE run_id = ? AND step_name = ?`, run.ID, name)
			})
		}
	}
	for _, name := range stamped {
		check(string(name)+" without a stamp", false, func() {
			exec(`UPDATE step_results SET validation_stamp = NULL WHERE run_id = ? AND step_name = ?`, run.ID, name)
		})
		for _, field := range []string{"HeadSHA", "Destination", "BaseRef", "BaseSHA", "TrustedConfigSHA", "ConfigDigest", "EvidenceDigest"} {
			// Only the test step leaves evidence behind.
			check(fmt.Sprintf("%s stamp without %s", name, field), field == "EvidenceDigest" && name != types.StepTest, func() {
				setStamp(name, map[string]string{field: ""})
			})
		}
	}

	// The run's own review settled every earlier answer on the branch, so only a
	// later answer there can contradict the record.
	for where, roundID := range otherRounds {
		for _, source := range []any{nil, RoundSelectionSourceAutoFix, RoundSelectionSourceUser, RoundSelectionSourceUserDeclined} {
			answered := source == RoundSelectionSourceUser || source == RoundSelectionSourceUserDeclined
			check(fmt.Sprintf("%s with selection %v", where, source), !answered || where != "later run on the fix/readme-heading", func() {
				exec(`UPDATE step_rounds SET selection_source = ? WHERE id = ?`, source, roundID)
			})
		}
	}

	runHeads := []string{"head_sha", "last_pushed_sha", "review_approved_head_sha", "ci_checks_head_sha", "declines_settled_head_sha"}
	for earlier := 1; earlier < 1<<(len(runHeads)+len(stamped)); earlier++ {
		var moved []string
		for i := range len(runHeads) + len(stamped) {
			if earlier&(1<<i) == 0 {
				continue
			}
			if i < len(runHeads) {
				moved = append(moved, runHeads[i])
			} else {
				moved = append(moved, string(stamped[i-len(runHeads)])+" stamp")
			}
		}
		// All nine at the earlier commit is a clean record of that commit.
		if len(moved) == len(runHeads)+len(stamped) {
			continue
		}
		check("at the earlier commit: "+strings.Join(moved, ", "), false, func() {
			for i := range len(runHeads) + len(stamped) {
				if earlier&(1<<i) == 0 {
					continue
				}
				if i < len(runHeads) {
					exec(`UPDATE runs SET `+runHeads[i]+` = ? WHERE id = ?`, earlierHead, run.ID)
				} else {
					setStamp(stamped[i-len(runHeads)], map[string]string{"HeadSHA": earlierHead})
				}
			}
		})
	}
	t.Logf("%d records checked", cases)
}
