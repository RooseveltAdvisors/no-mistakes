package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/agent"
	"github.com/kunchenguid/no-mistakes/internal/branchsync"
	"github.com/kunchenguid/no-mistakes/internal/config"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/git"
	"github.com/kunchenguid/no-mistakes/internal/ipc"
	"github.com/kunchenguid/no-mistakes/internal/paths"
	"github.com/kunchenguid/no-mistakes/internal/pipeline"
	"github.com/kunchenguid/no-mistakes/internal/pipeline/steps"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

func TestMain(m *testing.M) {
	// Fixture commits and fetches must not read the machine's git settings.
	os.Unsetenv("GIT_CONFIG_COUNT")
	os.Unsetenv("GIT_CONFIG_PARAMETERS")
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Exit(m.Run())
}

const (
	greenChecks = `[{"name":"build","state":"SUCCESS","bucket":"pass"}]`
	redChecks   = `[{"name":"build","state":"FAILURE","bucket":"fail"}]`
)

// The check may certify only what the pipeline itself proved at the delivered
// commit: checks that passed there, no waived gate, and every repository gate
// run on it. The executor, CI monitor, repair, gates, stamps and publisher are
// real. The steps that need a model or a network push record what they produce.
func TestPublisherCertifiesOnlyWhatThePipelineProved(t *testing.T) {
	bin := t.TempDir()
	buildFakeGH(t, bin)
	app := newGitHubApp(t, checkName)
	for _, tc := range []struct {
		name            string
		checks          string
		prState         string
		checksElsewhere bool
		noCI            bool
		noStamps        bool
		answerDocument  func(*pipeline.Executor) error
		gate            types.StepName
		status          types.RunStatus
		refusal         string
	}{
		{name: "checks pass at the delivered head", checks: greenChecks, status: types.RunChecksPassed},
		{name: "document finding approved", checks: greenChecks, answerDocument: func(executor *pipeline.Executor) error {
			return executor.Respond(types.StepDocument, types.ActionApprove, nil)
		}, status: types.RunChecksPassed, refusal: "a step was skipped, approved or declined in this run"},
		{name: "one document finding fixed and one declined", checks: greenChecks, answerDocument: func(executor *pipeline.Executor) error {
			_, err := executor.RespondWithOverrides(types.StepDocument, types.ActionFix, []string{"document-1"}, []string{"document-2"}, nil, nil, "")
			return err
		}, status: types.RunChecksPassed, refusal: "a step was skipped, approved or declined in this run"},
		{name: "rerun_resume left off", checks: greenChecks, noStamps: true, status: types.RunChecksPassed, refusal: "the run recorded no provenance: rerun_resume was off or the daemon was older"},
		{name: "PR closed before its checks finish, then reopened", checks: redChecks, prState: "CLOSED", status: types.RunCompleted, refusal: "the run did not end with passing checks"},
		{name: "checks pass at another head", checks: greenChecks, checksElsewhere: true, status: types.RunChecksPassed, refusal: "no checks passed at the delivered head"},
		{name: "trusted config declares no CI", checks: "[]", noCI: true, status: types.RunChecksPassed, refusal: "no checks passed at the delivered head"},
		{name: "CI repair leaves an earlier gate at the old head", checks: redChecks, gate: types.StepRebase, status: types.RunChecksPassed, refusal: "gate.rebase.readme has no validation stamp for the delivered head"},
		{name: "CI repair runs a later gate again", checks: redChecks, gate: types.StepReview, status: types.RunChecksPassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, baseHead := cloneFixture(t)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FAKE_CLI_MODE", "ci-gh")
			t.Setenv("FAKE_CLI_STATE", "OPEN")
			if tc.prState != "" {
				t.Setenv("FAKE_CLI_STATE", tc.prState)
			}
			t.Setenv("FAKE_CLI_CHECKS", tc.checks)
			t.Setenv("FAKE_CLI_PR_HEAD_SHA", "")

			root := paths.WithRoot(t.TempDir())
			must(t, root.EnsureDirs())
			database, err := db.Open(root.DB())
			must(t, err)
			defer database.Close()
			repo, err := database.InsertRepo(workDir, fixtureRemote, "main")
			must(t, err)
			repo.URLsVerified = true
			head := gitOutput(t, workDir, "rev-parse", "HEAD")
			record, err := database.InsertRun(repo.ID, "fix/readme-heading", head, baseHead)
			must(t, err)

			var stepsToRun []pipeline.Step
			for _, name := range types.AllSteps() {
				switch name {
				case types.StepCI:
					stepsToRun = append(stepsToRun, (&steps.CIStep{}).SetWaitForNextPoll(func(context.Context, time.Duration) error {
						return errors.New("every scripted reading settles without another poll")
					}))
				default:
					stepsToRun = append(stepsToRun, recordedStep{name: name, park: tc.answerDocument != nil && name == types.StepDocument, checksElsewhere: tc.checksElsewhere})
				}
				if name == tc.gate {
					stepsToRun = append(stepsToRun, &steps.CustomGateStep{Gate: config.Gate{Name: "readme", After: name, Command: "git show HEAD:README.md"}})
				}
			}
			cfg := &config.Config{RerunResume: !tc.noStamps, NoCI: tc.noCI, CITimeout: -1, AutoFix: config.AutoFix{CI: 1},
				CI:               config.CI{ReleaseAfterChecksPass: true, RevalidateRepairs: true},
				TrustedConfigSHA: baseHead, ReplayGlobalYAML: []byte("rerun_resume: true\n"), ReplayRepoYAML: []byte("no_ci: false\n")}
			parked := make(chan types.StepName, 1)
			executor := pipeline.NewExecutor(database, root, cfg, repairAgent{}, stepsToRun, func(event ipc.Event) {
				if event.StepName != nil && event.Status != nil && *event.Status == string(types.StepStatusAwaitingApproval) {
					parked <- *event.StepName
				}
			})
			executor.SetValidationResolver(steps.ResolveValidationStamp)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- executor.Execute(ctx, record, repo, workDir) }()
			if tc.answerDocument != nil {
				select {
				case <-parked:
					must(t, tc.answerDocument(executor))
				case err := <-done:
					t.Fatalf("pipeline ended before its document gate parked: %v", err)
				}
			}
			select {
			case step := <-parked:
				t.Fatalf("pipeline parked unexpectedly at %s", step)
			case err := <-done:
				must(t, err)
			}
			finished, err := database.GetRun(record.ID)
			must(t, err)
			if finished.Status != tc.status {
				t.Fatalf("run status = %s, want %s", finished.Status, tc.status)
			}
			if repaired := finished.HeadSHA != head; repaired != (tc.gate != "") {
				t.Fatalf("delivered head %s, submitted head %s", finished.HeadSHA, head)
			}

			got := app.publish(t, root.DB(), record.ID, finished.HeadSHA, livePR{head: finished.HeadSHA, baseRef: "main", repoID: 1296269, receiptApp: 574210})
			if tc.refusal == "" {
				got.assertConfirmed(t, finished.HeadSHA)
				if got.creates != 1 {
					t.Errorf("Check Run requests = %d, want 1", got.creates)
				}
			} else if !errors.Is(got.err, db.ErrNoProvenance) || !strings.HasSuffix(got.err.Error(), ": "+tc.refusal) || len(got.calls) != 0 {
				t.Errorf("refusal = %v, want %q before any GitHub request (%v)", got.err, tc.refusal, got.calls)
			}
			t.Logf("case=%q run=%s head=%s calls=%v receipt=%s refusal=%v", tc.name, finished.Status, finished.HeadSHA, got.calls, strings.TrimSpace(got.stdout), got.err)
		})
	}
}

// recordedStep leaves the durable facts its real step leaves after a clean pass.
type recordedStep struct {
	name                  types.StepName
	park, checksElsewhere bool
}

func (s recordedStep) Name() types.StepName { return s.name }

func (s recordedStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	head, err := git.HeadSHA(sctx.Ctx, sctx.WorkDir)
	if err != nil {
		return nil, err
	}
	outcome := &pipeline.StepOutcome{}
	switch s.name {
	case types.StepReview:
		outcome.ReviewApprovedHeadSHA = head
	case types.StepTest:
		if err := os.MkdirAll(sctx.EvidenceDir, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(sctx.EvidenceDir, "readme.txt"), []byte("# Hello World\n"), 0o644); err != nil {
			return nil, err
		}
	case types.StepDocument:
		if s.park && !sctx.Fixing {
			outcome.NeedsApproval = true
			outcome.Findings = `{"findings":[{"id":"document-1","severity":"warning","description":"README.md does not mention the new heading"},{"id":"document-2","severity":"warning","description":"CONTRIBUTING.md still quotes the old heading"}],"summary":"two gaps"}`
		}
	case types.StepPush:
		if err := sctx.DB.UpdateRunPublication(sctx.Run.ID, db.PushBinding{HeadSHA: head, TargetKind: "upstream",
			TargetFingerprint: branchsync.TargetFingerprint(sctx.Repo.UpstreamURL), Ref: "refs/heads/" + sctx.Run.Branch}); err != nil {
			return nil, err
		}
		// GitHub reports the checks of whatever commit the PR has now.
		reported := head
		if s.checksElsewhere {
			reported = sctx.Run.BaseSHA
		}
		if err := os.Setenv("FAKE_CLI_PR_HEAD_SHA", reported); err != nil {
			return nil, err
		}
	case types.StepPR:
		outcome.PRURL = "https://github.com/" + fixtureRepo + "/pull/17"
		if err := sctx.DB.UpdateRunPRURL(sctx.Run.ID, outcome.PRURL); err != nil {
			return nil, err
		}
	}
	return outcome, nil
}

// repairAgent fixes the failing check, so the next reading of it is green.
type repairAgent struct{}

func (repairAgent) Name() string { return "claude" }
func (repairAgent) Close() error { return nil }

func (repairAgent) Run(_ context.Context, opts agent.RunOpts) (*agent.Result, error) {
	if err := os.WriteFile(filepath.Join(opts.CWD, "README.md"), []byte("# Hello World\n\nBuild fixed.\n"), 0o644); err != nil {
		return nil, err
	}
	if err := os.Setenv("FAKE_CLI_CHECKS", greenChecks); err != nil {
		return nil, err
	}
	return &agent.Result{Output: []byte(`{"summary":"fix the README build"}`), Text: "fixed the README build"}, nil
}

// cloneFixture returns a clone whose GitHub origin resolves to a local bare
// repository, with one commit on top of main, and main's commit.
func cloneFixture(t *testing.T) (workDir, base string) {
	t.Helper()
	dir := t.TempDir()
	upstream := filepath.Join(dir, "upstream.git")
	workDir = filepath.Join(dir, "work")
	globalConfig := filepath.Join(dir, "gitconfig")
	must(t, os.WriteFile(globalConfig, fmt.Appendf(nil, "[user]\n\tname = Mona Lisa\n\temail = mona@example.com\n[core]\n\tautocrlf = false\n[url %q]\n\tinsteadOf = %s\n", filepath.ToSlash(upstream), fixtureRemote), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", globalConfig)
	gitOutput(t, dir, "init", "--bare", "-b", "main", upstream)
	gitOutput(t, dir, "init", "-b", "main", workDir)
	gitOutput(t, workDir, "remote", "add", "origin", fixtureRemote)
	for _, readme := range []string{"Hello World!\n", "# Hello World\n"} {
		must(t, os.WriteFile(filepath.Join(workDir, "README.md"), []byte(readme), 0o644))
		gitOutput(t, workDir, "add", "README.md")
		gitOutput(t, workDir, "commit", "-m", "Update README")
		if base == "" {
			base = gitOutput(t, workDir, "rev-parse", "HEAD")
			gitOutput(t, workDir, "push", "origin", "main")
			gitOutput(t, workDir, "checkout", "-b", "fix/readme-heading")
		}
	}
	return workDir, base
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git.Run(t.Context(), dir, args...)
	must(t, err)
	return strings.TrimSpace(out)
}

func buildFakeGH(t *testing.T, bin string) {
	t.Helper()
	name := "gh"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	build := exec.Command("go", "build", "-race=false", "-o", filepath.Join(bin, name), "github.com/kunchenguid/no-mistakes/internal/pipeline/fakecli")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the gh stand-in: %v\n%s", err, out)
	}
}
