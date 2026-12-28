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
// run on it. The executor, Review, CI monitor, repair, gates, stamps and
// publisher are real. The other steps, which need a model or a network push,
// record what they produce.
func TestPublisherCertifiesOnlyWhatThePipelineProved(t *testing.T) {
	bin := t.TempDir()
	buildFakeGH(t, bin)
	app := newGitHubApp(t, checkName)
	for _, tc := range []struct {
		name string
		scriptedRun
		refusal string
	}{
		{name: "checks pass at the delivered head", scriptedRun: scriptedRun{checks: greenChecks, status: types.RunChecksPassed}},
		{name: "document finding approved", scriptedRun: scriptedRun{checks: greenChecks, documentFindings: twoDocumentGaps, answer: approve(types.StepDocument), status: types.RunChecksPassed}, refusal: waivedHere},
		{name: "one document finding fixed and one declined", scriptedRun: scriptedRun{checks: greenChecks, documentFindings: twoDocumentGaps, answer: func(executor *pipeline.Executor) error {
			_, err := executor.RespondWithOverrides(types.StepDocument, types.ActionFix, []string{"document-1"}, []string{"document-2"}, nil, nil, "")
			return err
		}, status: types.RunChecksPassed}, refusal: waivedHere},
		{name: "rerun_resume left off", scriptedRun: scriptedRun{checks: greenChecks, noStamps: true, status: types.RunChecksPassed}, refusal: "the run recorded no provenance: rerun_resume was off or the daemon was older"},
		{name: "PR closed before its checks finish, then reopened", scriptedRun: scriptedRun{checks: redChecks, prState: "CLOSED", status: types.RunCompleted}, refusal: "the run did not end with passing checks"},
		{name: "checks pass at another head", scriptedRun: scriptedRun{checks: greenChecks, checksElsewhere: true, status: types.RunChecksPassed}, refusal: "no checks passed at the delivered head"},
		{name: "trusted config declares no CI", scriptedRun: scriptedRun{checks: "[]", noCI: true, status: types.RunChecksPassed}, refusal: "no checks passed at the delivered head"},
		{name: "CI repair leaves an earlier gate at the old head", scriptedRun: scriptedRun{checks: redChecks, gate: types.StepRebase, status: types.RunChecksPassed}, refusal: "gate.rebase.readme has no validation stamp for the delivered head"},
		{name: "CI repair runs a later gate again", scriptedRun: scriptedRun{checks: redChecks, gate: types.StepReview, status: types.RunChecksPassed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch := newBranch(t, bin)
			finished := branch.run(t, tc.scriptedRun)
			branch.publish(t, app, finished, tc.refusal)
		})
	}
}

// Green must never hide an override, so a finding someone declined blocks the
// check for its branch, also in later runs whose reviewer is told not to raise
// it again, until its code is fixed.
func TestPublisherRefusesWhileADeclinedFindingStands(t *testing.T) {
	bin := t.TempDir()
	buildFakeGH(t, bin)
	app := newGitHubApp(t, checkName)
	branch := newBranch(t, bin)
	const (
		headingLevel = `{"findings":[{"id":"review-1","severity":"warning","file":"README.md","line":1,"action":"ask-user","review_scope":"source","description":"the page now has two top-level headings"}],"reviewed_paths":["README.md"],"risk_level":"low","risk_rationale":"one heading","risk_scope":"source-or-external"}`
		saysGone     = `{"findings":[],"resolved_declines":[{"id":"declined-1","reason":"the heading is now second level"}],"reviewed_paths":["README.md"],"risk_level":"low","risk_rationale":"one heading","risk_scope":"source-or-external"}`
		stillStands  = "a finding declined earlier on this branch still stands"
	)
	green := scriptedRun{checks: greenChecks, status: types.RunChecksPassed}
	declining := scriptedRun{checks: greenChecks, status: types.RunChecksPassed, review: headingLevel, answer: approve(types.StepReview)}
	confirming := scriptedRun{checks: greenChecks, status: types.RunChecksPassed, review: saysGone}

	t.Log("the finding is declined")
	branch.publish(t, app, branch.run(t, declining), waivedHere)
	t.Log("the same commit runs again, and the review calls the finding gone")
	branch.publish(t, app, branch.run(t, confirming), stillStands)
	branch.commit(t, "# Hello World\n\nWelcome.\n")
	t.Log("other code changes, and the review does not mention the finding")
	branch.publish(t, app, branch.run(t, green), stillStands)
	branch.commit(t, "## Hello World\n\nWelcome.\n")
	t.Log("the heading is fixed, and the review calls the finding gone")
	fixed := branch.run(t, confirming)
	branch.publish(t, app, fixed, "")
	t.Log("a later run declines a finding at that same commit")
	branch.publish(t, app, branch.run(t, declining), waivedHere)
	branch.publish(t, app, fixed, "a later run on this branch answered a finding")
}

const (
	cleanReview     = `{"findings":[],"reviewed_paths":["README.md"],"risk_level":"low","risk_rationale":"one heading","risk_scope":"source-or-external"}`
	twoDocumentGaps = `{"findings":[{"id":"document-1","severity":"warning","description":"README.md does not mention the new heading"},{"id":"document-2","severity":"warning","description":"CONTRIBUTING.md still quotes the old heading"}],"summary":"two gaps"}`
	waivedHere      = "a step was skipped, approved or declined in this run"
)

func approve(step types.StepName) func(*pipeline.Executor) error {
	return func(executor *pipeline.Executor) error { return executor.Respond(step, types.ActionApprove, nil) }
}

// scriptedRun is one pipeline run: what GitHub, the reviewer and the operator
// answer in it, and how it must end.
type scriptedRun struct {
	checks           string
	prState          string
	checksElsewhere  bool
	noCI             bool
	noStamps         bool
	review           string
	documentFindings string
	answer           func(*pipeline.Executor) error
	gate             types.StepName
	status           types.RunStatus
}

// branchFixture is a pushed branch whose runs share one trusted store.
type branchFixture struct {
	workDir, base string
	root          *paths.Paths
	database      *db.DB
	repo          *db.Repo
}

func newBranch(t *testing.T, bin string) *branchFixture {
	t.Helper()
	b := &branchFixture{root: paths.WithRoot(t.TempDir())}
	b.workDir, b.base = cloneFixture(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_CLI_MODE", "ci-gh")
	must(t, b.root.EnsureDirs())
	var err error
	b.database, err = db.Open(b.root.DB())
	must(t, err)
	t.Cleanup(func() { b.database.Close() })
	b.repo, err = b.database.InsertRepo(b.workDir, fixtureRemote, "main")
	must(t, err)
	b.repo.URLsVerified = true
	return b
}

func (b *branchFixture) commit(t *testing.T, readme string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(b.workDir, "README.md"), []byte(readme), 0o644))
	gitOutput(t, b.workDir, "commit", "-am", "Update README")
}

func (b *branchFixture) run(t *testing.T, script scriptedRun) *db.Run {
	t.Helper()
	t.Setenv("FAKE_CLI_STATE", "OPEN")
	if script.prState != "" {
		t.Setenv("FAKE_CLI_STATE", script.prState)
	}
	t.Setenv("FAKE_CLI_CHECKS", script.checks)
	t.Setenv("FAKE_CLI_PR_HEAD_SHA", "")
	head := gitOutput(t, b.workDir, "rev-parse", "HEAD")
	record, err := b.database.InsertRun(b.repo.ID, "fix/readme-heading", head, b.base)
	must(t, err)

	var stepsToRun []pipeline.Step
	for _, name := range types.AllSteps() {
		switch name {
		case types.StepReview:
			stepsToRun = append(stepsToRun, &steps.ReviewStep{})
		case types.StepCI:
			stepsToRun = append(stepsToRun, (&steps.CIStep{}).SetWaitForNextPoll(func(context.Context, time.Duration) error {
				return errors.New("every scripted reading settles without another poll")
			}))
		default:
			stepsToRun = append(stepsToRun, recordedStep{name: name, documentFindings: script.documentFindings, checksElsewhere: script.checksElsewhere})
		}
		if name == script.gate {
			stepsToRun = append(stepsToRun, &steps.CustomGateStep{Gate: config.Gate{Name: "readme", After: name, Command: "git show HEAD:README.md"}})
		}
	}
	cfg := &config.Config{RerunResume: !script.noStamps, NoCI: script.noCI, CITimeout: -1, AutoFix: config.AutoFix{CI: 1},
		CI:               config.CI{ReleaseAfterChecksPass: true, RevalidateRepairs: true},
		TrustedConfigSHA: b.base, ReplayGlobalYAML: []byte("rerun_resume: true\n"), ReplayRepoYAML: []byte("no_ci: false\n")}
	parked := make(chan types.StepName, 1)
	review := script.review
	if review == "" {
		review = cleanReview
	}
	executor := pipeline.NewExecutor(b.database, b.root, cfg, scriptedAgent{review: review}, stepsToRun, func(event ipc.Event) {
		if event.StepName != nil && event.Status != nil && *event.Status == string(types.StepStatusAwaitingApproval) {
			parked <- *event.StepName
		}
	})
	executor.SetValidationResolver(steps.ResolveValidationStamp)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- executor.Execute(ctx, record, b.repo, b.workDir) }()
	if script.answer != nil {
		select {
		case <-parked:
			must(t, script.answer(executor))
		case err := <-done:
			t.Fatalf("pipeline ended before a gate parked: %v", err)
		}
	}
	select {
	case step := <-parked:
		t.Fatalf("pipeline parked unexpectedly at %s", step)
	case err := <-done:
		must(t, err)
	}
	finished, err := b.database.GetRun(record.ID)
	must(t, err)
	if finished.Status != script.status {
		t.Fatalf("run status = %s, want %s", finished.Status, script.status)
	}
	if repaired := finished.HeadSHA != head; repaired != (script.gate != "") {
		t.Fatalf("delivered head %s, submitted head %s", finished.HeadSHA, head)
	}
	return finished
}

// publish asks for the check of one finished run and compares the answer with
// refusal, where an empty one means a confirmed check.
func (b *branchFixture) publish(t *testing.T, app githubApp, run *db.Run, refusal string) {
	t.Helper()
	got := app.publish(t, b.root.DB(), run.ID, run.HeadSHA, livePR{head: run.HeadSHA, baseRef: "main", repoID: 1296269, receiptApp: 574210})
	if refusal == "" {
		got.assertConfirmed(t, run.HeadSHA)
		if got.creates != 1 {
			t.Errorf("Check Run requests = %d, want 1", got.creates)
		}
	} else if !errors.Is(got.err, db.ErrNoProvenance) || !strings.HasSuffix(got.err.Error(), ": "+refusal) || len(got.calls) != 0 {
		t.Errorf("refusal = %v, want %q before any GitHub request (%v)", got.err, refusal, got.calls)
	}
	t.Logf("run=%s head=%s calls=%v receipt=%s refusal=%v", run.Status, run.HeadSHA, got.calls, strings.TrimSpace(got.stdout), got.err)
}

// recordedStep leaves the durable facts its real step leaves after a clean pass.
type recordedStep struct {
	name             types.StepName
	documentFindings string
	checksElsewhere  bool
}

func (s recordedStep) Name() types.StepName { return s.name }

func (s recordedStep) Execute(sctx *pipeline.StepContext) (*pipeline.StepOutcome, error) {
	head, err := git.HeadSHA(sctx.Ctx, sctx.WorkDir)
	if err != nil {
		return nil, err
	}
	outcome := &pipeline.StepOutcome{}
	switch s.name {
	case types.StepTest:
		if err := os.MkdirAll(sctx.EvidenceDir, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(sctx.EvidenceDir, "readme.txt"), []byte("# Hello World\n"), 0o644); err != nil {
			return nil, err
		}
	case types.StepDocument:
		if s.documentFindings != "" && !sctx.Fixing {
			outcome.NeedsApproval = true
			outcome.Findings = s.documentFindings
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

// scriptedAgent gives the scripted review, and fixes a failing check so that
// the next reading of it is green.
type scriptedAgent struct{ review string }

func (scriptedAgent) Name() string { return "claude" }
func (scriptedAgent) Close() error { return nil }

func (a scriptedAgent) Run(_ context.Context, opts agent.RunOpts) (*agent.Result, error) {
	if opts.Purpose == "review" {
		return &agent.Result{Output: []byte(a.review)}, nil
	}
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
