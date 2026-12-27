package pipeline

import (
	"errors"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

// The native publisher must not certify a run completed through a gate waiver
// even when the older override_reason contract leaves the completed row clean.
func TestExecutorProvenanceRequiresUnwaivedCompletion(t *testing.T) {
	for _, variant := range []string{"clean", "approve document"} {
		t.Run(variant, func(t *testing.T) {
			database, paths, run, repo := setupTest(t)
			workDir := t.TempDir()
			initGitRepo(t, workDir)
			head, err := git.HeadSHA(t.Context(), workDir)
			if err != nil {
				t.Fatal(err)
			}
			run.HeadSHA = head
			if err := database.UpdateRunPublication(run.ID, db.PushBinding{HeadSHA: head, TargetKind: "upstream", Ref: "refs/heads/feature"}); err != nil {
				t.Fatal(err)
			}
			if err := database.UpdateRunPRURL(run.ID, "https://github.com/test/repo/pull/17"); err != nil {
				t.Fatal(err)
			}
			review := newPassStep(types.StepReview)
			review.outcome.ReviewApprovedHeadSHA = head
			document := newPassStep(types.StepDocument)
			if variant == "approve document" {
				document = newApprovalStep(types.StepDocument, `{"findings":[{"id":"D1","severity":"warning","description":"Document the new command"}]}`)
			}
			steps := []Step{newPassStep(types.StepIntent), newPassStep(types.StepRebase), review, newPassStep(types.StepTest), document,
				newPassStep(types.StepLint), newPassStep(types.StepPush), newPassStep(types.StepPR), newPassStep(types.StepCI)}
			parked := make(chan struct{}, 1)
			exec := NewExecutor(database, paths, &config.Config{RerunResume: true}, nil, steps, func(event ipc.Event) {
				if event.StepName != nil && *event.StepName == types.StepDocument && event.Status != nil && *event.Status == string(types.StepStatusAwaitingApproval) {
					parked <- struct{}{}
				}
			})
			exec.SetValidationResolver(func(*StepContext) (*db.ValidationStamp, error) {
				return &db.ValidationStamp{HeadSHA: head, Destination: "origin:fixture", BaseRef: "main", BaseSHA: head, TrustedConfigSHA: head, ConfigDigest: "config"}, nil
			})
			done, _ := startExecutor(t, exec, run, repo, workDir)
			if variant == "approve document" {
				select {
				case <-parked:
				case err := <-done:
					t.Fatalf("pipeline ended before the document gate parked: %v", err)
				case <-time.After(30 * time.Second):
					t.Fatal("document gate did not park")
				}
				if err := exec.Respond(types.StepDocument, types.ActionApprove, nil); err != nil {
					t.Fatal(err)
				}
			}
			waitExecutorDone(t, done)
			result, err := database.ReadProvenance(t.Context(), run.ID)
			if variant == "approve document" {
				if !errors.Is(err, db.ErrNoProvenance) {
					t.Fatalf("document approval qualified for provenance: %+v, %v", result, err)
				}
				return
			}
			if err != nil || result.Head != head || len(result.Steps) != 3 {
				t.Fatalf("unwaived exact-head pipeline did not qualify: %+v, %v", result, err)
			}
		})
	}
}
