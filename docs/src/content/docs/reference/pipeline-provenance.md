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

Use a fresh full run on a daemon that supports provenance recording, with the
trusted global `rerun_resume: true` option to record per-step validation
stamps. For a result before merge, the daemon must take the existing trusted
`ci.release_after_checks_pass` path. Leave the provenance context unpublished
until success; an in-progress provenance check would make CI wait for itself.
Supply an explicit run intent so best-effort intent discovery does not skip a
step. Run against the registered GitHub.com upstream (`origin`); alternate
integration selections and checkpoint-carried rows are not supported. A run
that repairs files after earlier validation must fully validate the final head
before it can qualify. `handed_off`, old unstamped runs, nonterminal runs,
skips, unresolved approvals, and explicit gate approvals or finding declines
are not eligible. Ordinary human-selected repairs that subsequently pass
validation are not approvals.

The publisher checks the native run status, the PR and upstream in the record,
the delivered and reviewed SHA, and clean completion of every step. Each of
Review, Test and Document must hold an exact-head stamp for the same upstream
and live PR base branch. Test must have finalized its evidence stamp. The
publisher then looks up the open PR using the App installation token and
matches the live PR number, base repository ID and name, and exact head. The
publication always addresses the evaluated SHA, even if another push occurs
between read and write. It cannot green the replacement SHA.

The only write is a `completed` Check Run with conclusion `success`, name
`Pipeline provenance`, and `external_id` `no-mistakes:v1:<native-run-id>` on
that repository and SHA. Standard output reports GitHub's check ID, App ID,
head, name, status, conclusion and external ID on confirmed success; refusals
exit nonzero. No pending, neutral, skipped or failing Check Run is emitted.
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
