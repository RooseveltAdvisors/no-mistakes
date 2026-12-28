---
title: Pipeline provenance publisher
description: Publish an exact-head result with a dedicated GitHub App.
---

`Pipeline provenance` is a GitHub Check Run reported by a dedicated GitHub App.
It certifies an eligible native no-mistakes run in a trusted store at the open
PR's current head. The publisher neither reads nor changes the legacy PR-body
attestation; existing users can continue to use that compatibility check.

## Trust boundary

Build the publisher and pipeline daemon from a trusted revision. Run the
publisher as a separate service identity from the daemon and every PR execution
runner. Mount or supply the App private key from that service's secret store,
readable only by that identity. Do not put it in repository config, a repository
secret available to PR or base-side workflows, the pipeline environment, or
agent instructions. The publisher gets read-only access to the trusted SQLite
store, including the WAL if that store is live. Keep the daemon's store, config,
and control socket inaccessible to code under test and agents executing that
code. A stock same-user daemon/worktree setup is not this isolation boundary.
A read-only publisher cannot turn an attacker-writable database into proof.
Never accept a contributor's database, exported receipt, binary, or path. The
trusted operator or dispatcher selects the store, trusted installation and
repository bindings; it must not expose the command and its options as a PR API.
Deploying and verifying this isolation is required before enabling the check as
merge authority.

Create a dedicated GitHub.com App with repository **Checks: write** and
**Pull requests: read** permissions (and GitHub's implicit Metadata read).
No webhooks, Contents write, Actions write, or administration permissions are
required. Install it only on repositories it should certify. Keep its numeric
App ID, installation ID, repository ID and `owner/repo` in the trusted
publisher configuration. Do not reuse a trusted store for a replacement
repository at the same slug; enroll the new numeric ID with a fresh store.
The publisher authenticates as the App and requests
an installation token scoped to just the configured numeric repository ID,
with checks write and PR read. It does not use `gh`, a PAT, or `GITHUB_TOKEN`.
A disposable installation must use a separate App and key from production.

## Invocation and result

Build with `make build-provenance`. From the isolated publisher, using its
trusted configuration, invoke the following after the daemon reaches terminal
completion. Variable names represent trusted operator values, not PR fields.

```sh
no-mistakes-provenance \
  -db "$TRUSTED_PIPELINE_DB" -app-key-file "$APP_KEY_PATH" \
  -repo "$REPOSITORY" -repo-id "$REPOSITORY_ID" \
  -app-id "$APP_ID" -installation-id "$INSTALLATION_ID" \
  -pr "$PR_NUMBER" -run "$NATIVE_RUN_ID"
```

Use a fresh full run on a daemon that supports provenance recording, with two
trusted options. The global `rerun_resume: true` records per-step validation
stamps.
[`ci.release_after_checks_pass: true`](/no-mistakes/reference/repo-config/#cirelease_after_checks_pass)
ends the run at its green checks while the PR is still open. Leave the
provenance context unpublished until success; an in-progress provenance check
would make CI wait for itself. Supply an explicit run intent so best-effort
intent discovery does not skip a step.

A run qualifies only when all of these hold in the trusted store:

- It ended as `checks_passed`, and the commit whose checks the CI step read as
  green is the delivered commit. A run that ended as `completed`, because its PR
  was merged or closed, records no passing checks and stays ineligible after a
  reopen. A run released under a `no_ci` declaration read no checks and is
  ineligible too.
- The delivered commit is the one that was reviewed and pushed.
- Every step completed cleanly. Skips, approvals and findings declined in the run
  disqualify the run for good, even when a later repair validates again.
  Human-selected repairs that then pass validation are not approvals.
- Review, Test, Document and every [repository gate](/no-mistakes/reference/repo-config/#gates)
  hold a validation stamp for the delivered commit, the same upstream and the
  live PR base branch. Test must have finalized its evidence stamp.
- No finding declined in an earlier run on the branch still stands, and no later
  run on the branch recorded an answer to a finding.

A decline outlives its run because later runs tell their agents
[not to raise the finding again](/no-mistakes/reference/pipeline-steps/). It
covers every Review, Test, Document or Lint finding of severity `error` or
`warning`, or with action `ask-user`, that a gate response left unfixed: an
approval, a skip, an abort, or an ignored finding. In a run that records
provenance, Review is given these findings and must name each one whose problem
a later code change removed. A finding it does not name, a finding declined in a
run that already held the commit, and a recorded answer that cannot be read all
keep the check refused. A run holds the commit it was started with and every one
it is recorded as having validated, pushed or ended at. Every later run settles
the findings again. CI and repository gates are not part of this: they measure
the delivered commit without knowing the decision.

Some declined findings have no code change that removes them: one that was wrong,
and one that was right about something outside the code, such as the environment
Test ran in. The branch then stays refused. Deliver the change from a new branch,
where a run starts without that decision and has to end clean itself. An
administrator can merge the refused branch only where its protection allows a
bypass, and the [setup below](#required-check-integration) allows none.

A check that is already published is not withdrawn when someone declines a
finding later at the same commit.

Any commit the pipeline makes after Review moves the delivered commit, and a
step or gate that does not run again keeps its result for the earlier one:

- When Test, Document or Lint commits a change, Review does not run again, so
  that run does not qualify.
- A CI repair is published without validating again by default, so that run does
  not qualify either. With `ci.revalidate_repairs: true` validation restarts at
  Review, and the run can qualify unless the repository has a gate anchored after
  Rebase, which that restart does not repeat.

Start a fresh run at the new commit in these cases. It can qualify when no step
has anything left to commit.

`handed_off` runs, runs recorded by an older daemon or with `rerun_resume` off,
checkpoint-carried steps and alternate integration selections are not supported.

The upstream (`origin`) must name the GitHub.com repository as
`https://github.com/owner/repo`, `git@github.com:owner/repo`,
`ssh://git@github.com/owner/repo`, or `ssh://git@ssh.github.com:443/owner/repo`,
each with or without `.git`. The publisher does not run Git or SSH, so it does
not resolve SSH host aliases or `insteadOf` rewrites and refuses those names.

The publisher then looks up the open PR using the App installation token and
matches the live PR number, base repository ID and name, and exact head. The
publication always addresses the evaluated SHA, even if another push occurs
between read and write. It cannot green the replacement SHA.

The only write is a `completed` Check Run with conclusion `success`, name
`Pipeline provenance`, and `external_id` `no-mistakes:v1:<native-run-id>` on
that repository and SHA. Standard output reports GitHub's check ID, App ID,
head, name, status, conclusion and external ID on confirmed success; refusals
exit nonzero and name the first unmet condition. No pending, neutral, skipped or
failing Check Run is emitted.
If the create response is not confirmed, query the repository's check runs on
the exact head and match the App ID, check name and external ID before any
retry. GitHub's create endpoint is not idempotent. Do not retry an ambiguous
write without reconciling it.

## Required-check integration

After a disposable-repository test succeeds, configure the exact check name
with its expected **numeric GitHub App ID** (`app_id` for classic branch
protection, `integration_id` for a ruleset). Do not use the installation ID,
select any source, or bind GitHub Actions. A same-named check from a different
App is not this check. Require pull requests with no bypass, enforce the rule
for administrators, and leave other required checks in place. Keep the legacy
check advisory only after the replacement has been proven. The published
result is scoped to a repository and commit, not a unique PR or merge
candidate. Do not assume this meets a merge-queue or strict base freshness
policy without verifying the candidate SHA GitHub requires.

`cmd/no-mistakes-provenance/testdata/acceptance.json` contains the publisher's
acceptance cases. Use the following additional cases on a disposable private
repository with equivalent protection before configuring any production rule:

1. Let the other required checks pass on an open PR with no native run. Verify
   GitHub refuses to merge, including under an administrator subject to the rule.
2. Repeat after an exact-head legacy body is entered, after a PR modifies its
   own workflow to report the same check name, and after a second App writes a
   same-named success. The required App context must remain unsatisfied.
3. Complete a fresh real native run at that exact head in the isolated pipeline.
   Publish and read back the Check Run through GitHub. Verify its `app.id`,
   `head_sha`, name and conclusion, and verify GitHub permits merging only then.
4. Push a new commit without running the pipeline. Verify the old success is
   still attached only to the previous SHA and GitHub refuses to merge again.

A local REST stand-in can validate what the publisher sends, not what GitHub
will accept as a merge requirement.
