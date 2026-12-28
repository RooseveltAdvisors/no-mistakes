package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kunchenguid/no-mistakes/internal/branchsync"
	"github.com/kunchenguid/no-mistakes/internal/db"
	"github.com/kunchenguid/no-mistakes/internal/types"
)

const (
	fixtureRepo   = "octocat/Hello-World"
	fixtureRemote = "https://github.com/" + fixtureRepo + ".git"
	fixtureHead   = "7fd1a60b01f91b314f59955a4e4d4e80d8edf11d"
	fixtureBase   = "553c2077aacd644c59e3cda4e51ef02556859dc2"
)

// Editable PR text must never count as proof: only a clean completion that the
// trusted store recorded at the open PR's exact head may publish the check.
// Each case goes through the command entry, real SQLite reads, and HTTP requests.
func TestPublisherAcceptance(t *testing.T) {
	var matrix struct {
		Check string
		Cases []struct {
			ID          string
			CheckRuns   int `json:"check_runs"`
			Unconfirmed bool
		}
	}
	data, err := os.ReadFile("testdata/acceptance.json")
	must(t, err)
	must(t, json.Unmarshal(data, &matrix))
	path := filepath.Join(t.TempDir(), "pipeline.db")
	database, err := db.Open(path)
	must(t, err)
	defer database.Close()
	app := newGitHubApp(t, matrix.Check)
	for _, scenario := range matrix.Cases {
		t.Run(scenario.ID, func(t *testing.T) {
			runID := writeRun(t, database, scenario.ID)
			pr := livePR{head: fixtureHead, baseRef: "main", repoID: 1296269, receiptApp: 574210}
			switch scenario.ID {
			case "different GitHub repository ID":
				pr.repoID++
			case "new PR head":
				pr.head = fixtureBase
			case "retargeted PR":
				pr.baseRef = "release"
			case "installation refused":
				pr.refuseInstallation = true
			case "different App receipt":
				pr.receiptApp++
			}
			if scenario.CheckRuns == 0 {
				pr.body = "Updates from [git push no-mistakes](https://github.com/kunchenguid/no-mistakes)\n<!-- no-mistakes-pipeline-attestation:v1 {\"head_sha\":\"" + pr.head + "\",\"steps\":[{\"step\":\"review\",\"status\":\"completed\"},{\"step\":\"test\",\"status\":\"completed\"},{\"step\":\"document\",\"status\":\"completed\"}]} -->"
			}
			got := app.publish(t, path, runID, fixtureHead, pr)
			if got.creates != scenario.CheckRuns {
				t.Errorf("Check Run requests = %d, want %d (%v)", got.creates, scenario.CheckRuns, got.err)
			}
			if scenario.CheckRuns == 1 && !scenario.Unconfirmed {
				got.assertConfirmed(t, fixtureHead)
			} else if got.err == nil || got.stdout != "" {
				t.Errorf("unqualified result: err = %v, stdout = %q", got.err, got.stdout)
			}
			t.Logf("case=%s check_creates=%d calls=%v receipt=%s refusal=%v", scenario.ID, got.creates, got.calls, strings.TrimSpace(got.stdout), got.err)
		})
	}
}

// githubApp stands in for GitHub's REST endpoints and holds the App key that
// the publisher signs with.
type githubApp struct {
	check   string
	key     *rsa.PrivateKey
	keyPath string
}

type livePR struct {
	head, baseRef, body string
	repoID, receiptApp  int
	refuseInstallation  bool
}

type publication struct {
	creates int
	calls   []string
	stdout  string
	err     error
}

func newGitHubApp(t *testing.T, check string) githubApp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	must(t, err)
	app := githubApp{check, key, filepath.Join(t.TempDir(), "github-app.pem")}
	must(t, os.WriteFile(app.keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600))
	return app
}

// publish runs the command against the store and asserts every request it sends.
func (app githubApp) publish(t *testing.T, databasePath, runID, runHead string, pr livePR) publication {
	t.Helper()
	requests := make(chan string, 8)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			t.Error("GitHub request is missing the pinned API version")
		}
		if r.URL.Path == "/app/installations/93501/access_tokens" && r.Method == http.MethodPost {
			assertJWT(t, r.Header.Get("Authorization"), &app.key.PublicKey)
			var scope struct {
				IDs          []int64 `json:"repository_ids"`
				Permissions  map[string]string
				Repositories []string
			}
			if err := json.NewDecoder(r.Body).Decode(&scope); err != nil || len(scope.IDs) != 1 || scope.IDs[0] != 1296269 || len(scope.Permissions) != 2 || scope.Permissions["checks"] != "write" || scope.Permissions["pull_requests"] != "read" || len(scope.Repositories) != 0 {
				t.Errorf("installation token scope = %+v (%v)", scope, err)
			}
			if pr.refuseInstallation {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"token":"installation-fixture"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer installation-fixture" {
			t.Error("PR and Check Runs calls must use the installation token")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/" + fixtureRepo + "/pulls/17":
			fmt.Fprintf(w, `{"number":17,"state":"open","head":{"sha":%q},"base":{"ref":%q,"repo":{"id":%d,"full_name":%q}},"body":%q}`, pr.head, pr.baseRef, pr.repoID, fixtureRepo, pr.body)
		case "POST /repos/" + fixtureRepo + "/check-runs":
			var got checkWrite
			want := checkWrite{app.check, runHead, "completed", "success", "no-mistakes:v1:" + runID}
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got != want {
				t.Errorf("published check = %+v (%v), want %+v", got, err, want)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"id":438601361,"app":{"id":%d},"name":%q,"head_sha":%q,"status":"completed","conclusion":"success","external_id":%q}`, pr.receiptApp, app.check, runHead, want.ExternalID)
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	local, err := url.Parse(server.URL)
	must(t, err)
	client := server.Client()
	client.Transport = localGitHub{local.Host, client.Transport}
	var stdout bytes.Buffer
	var result publication
	result.err = run(t.Context(), client, []string{"-db", databasePath, "-app-key-file", app.keyPath, "-run", runID,
		"-repo", fixtureRepo, "-repo-id", "1296269", "-app-id", "574210", "-installation-id", "93501", "-pr", "17"}, &stdout, io.Discard)
	close(requests)
	result.stdout = stdout.String()
	for request := range requests {
		result.calls = append(result.calls, request)
		if strings.HasSuffix(request, "/check-runs") {
			result.creates++
		}
	}
	return result
}

func (p publication) assertConfirmed(t *testing.T, head string) {
	t.Helper()
	must(t, p.err)
	var receipt checkReceipt
	must(t, json.Unmarshal([]byte(p.stdout), &receipt))
	if receipt.ID != 438601361 || receipt.App.ID != 574210 || receipt.Head != head || receipt.Name != checkName {
		t.Errorf("unexpected confirmed check: %+v", receipt)
	}
}

type localGitHub struct {
	host string
	next http.RoundTripper
}

func (l localGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api.github.com" {
		return nil, fmt.Errorf("unexpected GitHub origin: %s", req.URL.Host)
	}
	copy := req.Clone(req.Context())
	copy.URL.Host, copy.Host = l.host, l.host
	return l.next.RoundTrip(copy)
}

func assertJWT(t *testing.T, bearer string, key *rsa.PublicKey) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(bearer, "Bearer "), ".")
	if len(parts) != 3 || !strings.HasPrefix(bearer, "Bearer ") {
		t.Error("installation token request did not carry an App JWT")
		return
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Issuer string `json:"iss"`
		Issued int64  `json:"iat"`
		Expiry int64  `json:"exp"`
	}
	if err != nil || json.Unmarshal(data, &claims) != nil || claims.Issuer != "574210" || claims.Issued <= 0 || claims.Expiry-claims.Issued != 600 {
		t.Error("JWT lacks the configured App issuer and bounded signing window")
	}
	digest := sha256.Sum256([]byte(strings.Join(parts[:2], ".")))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig) != nil {
		t.Error("GitHub App JWT signature did not verify with its configured key")
	}
}

// writeRun records a clean released run and then the one deviation its scenario
// names, through the same store calls the pipeline makes.
func writeRun(t *testing.T, database *db.DB, scenario string) string {
	t.Helper()
	remote := fixtureRemote
	switch scenario {
	case "different local repository":
		remote = "https://github.com/octocat/Spoon-Knife.git"
	case "SSH remote over port 443":
		remote = "ssh://git@ssh.github.com:443/" + fixtureRepo + ".git"
	case "look-alike SSH host":
		remote = "ssh://git@ssh.github.com.example.net:443/" + fixtureRepo + ".git"
	}
	repo, err := database.InsertRepo(t.TempDir(), remote, "main")
	must(t, err)
	run, err := database.InsertRun(repo.ID, "fix/readme-heading", fixtureHead, fixtureBase)
	must(t, err)
	if scenario == "body only" {
		return "01HME4ZX9AVZ28AMFG19PEE43W"
	}
	if scenario != "legacy run" {
		must(t, database.BeginProvenance(run.ID))
	}
	must(t, database.UpdateRunPRURL(run.ID, "https://github.com/"+fixtureRepo+"/pull/17"))
	must(t, database.UpdateRunPublication(run.ID, db.PushBinding{HeadSHA: fixtureHead, TargetKind: "upstream", TargetFingerprint: branchsync.TargetFingerprint(remote), Ref: "refs/heads/fix/readme-heading"}))
	steps := types.AllSteps()
	gate := types.CustomGateStepName(types.StepRebase, "licenses")
	if strings.HasSuffix(scenario, "custom gate") {
		steps = append(steps, gate)
	}
	for _, name := range steps {
		if scenario == "missing document" && name == types.StepDocument {
			continue
		}
		step, err := database.InsertStepResult(run.ID, name)
		must(t, err)
		if name == types.StepIntent && (scenario == "skipped optional step" || scenario == "skip then complete") {
			must(t, database.CompleteSkippedStep(step.ID, 0, 4, "", "intent extraction disabled"))
			if scenario == "skipped optional step" {
				continue
			}
		}
		switch {
		case name == types.StepCI && scenario != "completed without a CI verdict":
			checksHead := fixtureHead
			switch scenario {
			case "CI passed at another head":
				checksHead = fixtureBase
			case "declared no CI":
				checksHead = ""
			}
			must(t, database.SetRunCIChecksHead(run.ID, checksHead))
			must(t, database.CompleteCIStep(step.ID, run.ID, scenario == "declared no CI", 0, 23, ""))
		case name == types.StepReview:
			if scenario != "finding declined in an earlier run still stands" {
				must(t, database.SetRunDeclinesSettledHead(run.ID, fixtureHead))
			}
			must(t, database.CompleteReviewStep(step.ID, run.ID, fixtureHead, 0, 23, ""))
		default:
			must(t, database.CompleteStep(step.ID, 0, 23, ""))
		}
		if name == types.StepDocument && scenario == "waived then revalidated" {
			must(t, database.DisqualifyProvenanceForStep(step.ID))
			must(t, database.BeginProvenance(run.ID))
		}
		if name == types.StepTest && scenario == "test override" {
			must(t, database.SetStepOverrideReason(step.ID, "configured test command still failing"))
		}
		switch name {
		case types.StepReview, types.StepTest, types.StepDocument, gate:
			stamp := db.ValidationStamp{HeadSHA: fixtureHead, Destination: "origin:" + branchsync.TargetFingerprint(remote), BaseRef: "main",
				BaseSHA: fixtureBase, TrustedConfigSHA: fixtureBase, ConfigDigest: fmt.Sprintf("%x", sha256.Sum256([]byte("trusted pipeline config")))}
			if name == types.StepTest {
				stamp.EvidenceDigest = fmt.Sprintf("%x", sha256.Sum256([]byte("test evidence")))
			}
			if scenario == "stale "+string(name)+" stamp" || (name == gate && scenario == "stale custom gate") {
				stamp.HeadSHA = fixtureBase
			}
			if scenario == "different validation destination" {
				stamp.Destination = "origin:" + branchsync.TargetFingerprint("https://github.com/octocat/Spoon-Knife.git")
			}
			encoded, err := json.Marshal(stamp)
			must(t, err)
			value := string(encoded)
			must(t, database.SetStepValidationStamp(step.ID, &value))
		}
	}
	status := types.RunChecksPassed
	switch scenario {
	case "completed without a CI verdict":
		status = types.RunCompleted
	case "running":
		status = types.RunRunning
	}
	must(t, database.UpdateRunStatus(run.ID, status))
	if scenario == "finding declined in a later run" {
		later, err := database.InsertRun(repo.ID, run.Branch, fixtureHead, fixtureBase)
		must(t, err)
		step, err := database.InsertStepResult(later.ID, types.StepReview)
		must(t, err)
		findings := `{"findings":[{"id":"review-1","severity":"warning","description":"the page now has two top-level headings"}]}`
		round, err := database.InsertStepRound(step.ID, 1, "initial", &findings, nil, 23)
		must(t, err)
		must(t, database.SetStepRoundDeclined(round.ID))
	}
	return run.ID
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
