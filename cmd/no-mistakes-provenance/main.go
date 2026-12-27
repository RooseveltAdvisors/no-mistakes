// The publisher is a separate executable so the pipeline and its children do
// not need access to the GitHub App credential.
package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kunchenguid/no-mistakes/internal/branchsync"
	"github.com/kunchenguid/no-mistakes/internal/db"
)

const checkName = "Pipeline provenance"

var (
	slugPattern = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)
	headPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	runPattern  = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
)

type binding struct {
	repo                          string
	repoID, appID, installationID int64
	pr                            int64
}

type checkWrite struct {
	Name       string `json:"name"`
	Head       string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	ExternalID string `json:"external_id"`
}

type checkReceipt struct {
	checkWrite
	ID  int64 `json:"id"`
	App struct {
		ID int64 `json:"id"`
	} `json:"app"`
}

func main() {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	if err := run(context.Background(), client, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, client *http.Client, args []string, out, stderr io.Writer) error {
	flags := flag.NewFlagSet("no-mistakes-provenance", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var b binding
	var databasePath, keyPath, runID string
	flags.StringVar(&databasePath, "db", "", "absolute path to the trusted pipeline SQLite store")
	flags.StringVar(&keyPath, "app-key-file", "", "absolute path to the dedicated GitHub App RSA private key")
	flags.StringVar(&runID, "run", "", "native pipeline run ID")
	flags.StringVar(&b.repo, "repo", "", "allowlisted GitHub owner/repository")
	flags.Int64Var(&b.repoID, "repo-id", 0, "numeric GitHub repository ID")
	flags.Int64Var(&b.appID, "app-id", 0, "numeric GitHub App ID")
	flags.Int64Var(&b.installationID, "installation-id", 0, "numeric GitHub App installation ID")
	flags.Int64Var(&b.pr, "pr", 0, "GitHub pull request number")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || !filepath.IsAbs(databasePath) || strings.ContainsAny(databasePath, "?#%") || !filepath.IsAbs(keyPath) ||
		!runPattern.MatchString(runID) || !validSlug(b.repo) || b.repoID <= 0 || b.appID <= 0 || b.installationID <= 0 || b.pr <= 0 {
		return errors.New("supply the trusted store and key paths, run ID, repository, repository ID, App ID, installation ID and PR number")
	}
	database, err := db.OpenReadOnly(databasePath)
	if err != nil {
		return errors.New("cannot open the trusted pipeline store read-only")
	}
	defer database.Close()
	record, err := database.ReadProvenance(ctx, runID)
	if err != nil {
		if errors.Is(err, db.ErrNoProvenance) {
			return err
		}
		return errors.New("cannot read provenance from the trusted pipeline store")
	}
	prPath := b.repo + "/pull/" + strconv.FormatInt(b.pr, 10)
	if !headPattern.MatchString(record.Head) || !strings.EqualFold(record.PRURL, "https://github.com/"+prPath) || !isGitHubRemote(record.RemoteURL, b.repo) {
		return errors.New("native run does not belong to the configured GitHub repository and PR")
	}
	destination := "origin:" + branchsync.TargetFingerprint(record.RemoteURL)
	for _, stamp := range record.Steps {
		if stamp.Destination != destination {
			return errors.New("native step validated a different repository destination")
		}
	}
	jwt, err := appJWT(keyPath, b.appID, time.Now())
	if err != nil {
		return err
	}
	tokenRequest := struct {
		RepositoryIDs []int64           `json:"repository_ids"`
		Permissions   map[string]string `json:"permissions"`
	}{[]int64{b.repoID}, map[string]string{"checks": "write", "pull_requests": "read"}}
	var installation struct {
		Token string `json:"token"`
	}
	if err := request(ctx, client, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", b.installationID), jwt, tokenRequest, &installation, http.StatusCreated); err != nil {
		return fmt.Errorf("mint repository-scoped installation token: %w", err)
	}
	if installation.Token == "" {
		return errors.New("GitHub returned no installation token")
	}
	var pr struct {
		Number int64  `json:"number"`
		State  string `json:"state"`
		Head   struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				ID       int64  `json:"id"`
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	repoPath := "/repos/" + b.repo
	if err := request(ctx, client, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repoPath, b.pr), installation.Token, nil, &pr, http.StatusOK); err != nil {
		return fmt.Errorf("read live PR identity: %w", err)
	}
	if pr.Number != b.pr || pr.State != "open" || pr.Base.Repo.ID != b.repoID || !strings.EqualFold(pr.Base.Repo.FullName, b.repo) || pr.Head.SHA != record.Head {
		return errors.New("live PR does not match the native run's repository and exact head")
	}
	for _, stamp := range record.Steps {
		if stamp.BaseRef != pr.Base.Ref {
			return errors.New("native step validated a different PR base branch")
		}
	}
	want := checkWrite{checkName, record.Head, "completed", "success", "no-mistakes:v1:" + runID}
	var check checkReceipt
	if err := request(ctx, client, http.MethodPost, repoPath+"/check-runs", installation.Token, want, &check, http.StatusCreated); err != nil {
		return fmt.Errorf("Check Run publication not confirmed; reconcile before retrying: %w", err)
	}
	if check.ID <= 0 || check.App.ID != b.appID || check.checkWrite != want {
		return errors.New("Check Run publication not confirmed: GitHub returned a different App, check or head")
	}
	return json.NewEncoder(out).Encode(check)
}

func validSlug(value string) bool {
	_, repo, _ := strings.Cut(value, "/")
	return slugPattern.MatchString(value) && repo != "." && repo != ".."
}

func isGitHubRemote(remote, repo string) bool {
	if strings.HasPrefix(remote, "git@github.com:") {
		return strings.EqualFold(strings.TrimSuffix(strings.TrimPrefix(remote, "git@github.com:"), ".git"), repo)
	}
	u, err := url.Parse(remote)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Host)
	https := u.Scheme == "https" && u.User == nil && host == "github.com"
	// GitHub.com serves the same repositories over SSH on port 443 at ssh.github.com.
	ssh := u.Scheme == "ssh" && u.User != nil && u.User.String() == "git" && (host == "github.com" || host == "ssh.github.com:443")
	return (https || ssh) &&
		strings.EqualFold(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git"), repo)
}

func appJWT(path string, appID int64, now time.Time) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("cannot read the GitHub App private key file")
	}
	block, _ := pem.Decode(data)
	var key *rsa.PrivateKey
	if block != nil {
		switch block.Type {
		case "RSA PRIVATE KEY":
			key, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
		case "PRIVATE KEY":
			parsed, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
			key, _ = parsed.(*rsa.PrivateKey)
		}
	}
	if key == nil || key.N.BitLen() < 2048 {
		return "", errors.New("invalid GitHub App RSA private key")
	}
	encode := base64.RawURLEncoding.EncodeToString
	claims := fmt.Sprintf(`{"iat":%d,"exp":%d,"iss":%q}`, now.Add(-time.Minute).Unix(), now.Add(9*time.Minute).Unix(), strconv.FormatInt(appID, 10))
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode([]byte(claims))
	digest := sha256.Sum256([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", errors.New("cannot sign the GitHub App JWT")
	}
	return unsigned + "." + encode(signature), nil
}

func request(ctx context.Context, client *http.Client, method, path, bearer string, input, output any, wantStatus int) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return errors.New("cannot encode GitHub request")
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, body)
	if err != nil {
		return errors.New("cannot construct GitHub request")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("GitHub request did not complete")
	}
	defer res.Body.Close()
	if res.StatusCode != wantStatus {
		return fmt.Errorf("GitHub returned HTTP %d", res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(output); err != nil {
		return errors.New("cannot decode GitHub response")
	}
	return nil
}
