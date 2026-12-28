package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// BeginProvenance marks a run as recording waivers. A run from an older daemon
// or without rerun_resume is never marked, so it can never qualify.
// Re-entry must never clear a recorded waiver.
func (d *DB) BeginProvenance(runID string) error {
	_, err := d.sql.Exec(`UPDATE runs SET provenance_waived = 0 WHERE id = ? AND provenance_waived IS NULL`, runID)
	return err
}

// DisqualifyProvenanceForStep must complete before accepting a gate waiver.
// Revalidation can reset step rows and a crash can discard a queued response;
// neither may turn a recorded waiver back into a clean run.
func (d *DB) DisqualifyProvenanceForStep(stepID string) error {
	_, err := d.sql.Exec(`UPDATE runs SET provenance_waived = 1 WHERE id = (SELECT run_id FROM step_results WHERE id = ?) AND provenance_waived = 0`, stepID)
	return err
}

// SetRunCIChecksHead records the commit whose passing checks released the run,
// or clears it for an empty head. The CI step writes it before the step
// completes, so an interrupted release never leaves a finished run without it.
func (d *DB) SetRunCIChecksHead(runID, head string) error {
	_, err := d.sql.Exec(`UPDATE runs SET ci_checks_head_sha = NULLIF(?, '') WHERE id = ?`, head, runID)
	if err != nil {
		return fmt.Errorf("record released CI head: %w", err)
	}
	return nil
}

// SetRunDeclinesSettledHead records the commit at which no finding declined by
// an earlier run on this branch still stands, or clears it for an empty head.
// Every review pass writes it, so a later pass at the same commit that settles
// less never inherits an earlier pass's answer.
func (d *DB) SetRunDeclinesSettledHead(runID, head string) error {
	_, err := d.sql.Exec(`UPDATE runs SET declines_settled_head_sha = NULLIF(?, '') WHERE id = ?`, head, runID)
	if err != nil {
		return fmt.Errorf("record settled declines head: %w", err)
	}
	return nil
}

// RunHeldCommit reports whether the run is recorded as having been at commit.
// head_sha alone is only where the run ended: the pipeline moves it with every
// commit it makes, so a finding may have been declined at an earlier one.
func (d *DB) RunHeldCommit(runID, commit string) (bool, error) {
	var held bool
	err := d.sql.QueryRow(`SELECT EXISTS (SELECT 1 FROM runs WHERE id = ?1
			AND ?2 IN (head_sha, submitted_head_sha, review_approved_head_sha, last_pushed_sha))
		OR EXISTS (SELECT 1 FROM step_results s LEFT JOIN step_rounds sr ON sr.step_result_id = s.id WHERE s.run_id = ?1
			AND (sr.reviewed_head_sha = ?2 OR json_extract(s.validation_stamp, '$.HeadSHA') = ?2))`, runID, commit).Scan(&held)
	if err != nil {
		return false, fmt.Errorf("read commits held by run: %w", err)
	}
	return held, nil
}

// ProvenanceRecord contains the local half of an exact-head check. A publisher
// still has to bind it to a live PR and its configured GitHub repository.
type ProvenanceRecord struct {
	Head, PRURL, RemoteURL string
	Steps                  map[types.StepName]ValidationStamp
}

var ErrNoProvenance = errors.New("no eligible clean native pipeline record")

func (d *DB) ReadProvenance(ctx context.Context, runID string) (ProvenanceRecord, error) {
	// One statement keeps the run and all of its evidence on the same SQLite snapshot.
	rows, err := d.sql.QueryContext(ctx, `SELECT r.head_sha, COALESCE(r.pr_url, ''), repos.upstream_url, r.integration_destination,
		r.provenance_waived, r.status, r.error IS NOT NULL, COALESCE(r.ci_checks_head_sha, ''),
		COALESCE(r.last_pushed_sha, ''), COALESCE(r.review_approved_head_sha, ''),
		COALESCE(r.declines_settled_head_sha, ''),
		EXISTS (SELECT 1 FROM step_rounds sr JOIN step_results res ON res.id = sr.step_result_id JOIN runs later ON later.id = res.run_id
			WHERE later.repo_id = r.repo_id AND later.branch = r.branch AND later.id > r.id AND sr.selection_source IN (?, ?)),
		s.step_name, s.status, s.exit_code, s.completed_at, s.override_reason, s.approval_reason, s.skip_reason,
		s.carried_from, s.validation_stamp
		FROM runs r JOIN repos ON repos.id = r.repo_id JOIN step_results s ON s.run_id = r.id
		WHERE r.id = ?`, RoundSelectionSourceUser, RoundSelectionSourceUserDeclined, runID)
	if err != nil {
		return ProvenanceRecord{}, err
	}
	defer rows.Close()
	record := ProvenanceRecord{Steps: make(map[types.StepName]ValidationStamp)}
	seen := make(map[types.StepName]bool)
	for rows.Next() {
		var integrationJSON, stampJSON, override, approval, skip, carried *string
		var waived, exitCode *int
		var completed *int64
		var failed, decidedLater bool
		var checksHead, pushedHead, reviewedHead, settledHead string
		var runStatus types.RunStatus
		var name types.StepName
		var status types.StepStatus
		if err := rows.Scan(&record.Head, &record.PRURL, &record.RemoteURL, &integrationJSON,
			&waived, &runStatus, &failed, &checksHead, &pushedHead, &reviewedHead, &settledHead, &decidedLater,
			&name, &status, &exitCode, &completed, &override, &approval, &skip, &carried, &stampJSON); err != nil {
			return ProvenanceRecord{}, err
		}
		refusal := ""
		switch {
		case waived == nil:
			refusal = "the run recorded no provenance: rerun_resume was off or the daemon was older"
		case *waived != 0:
			refusal = "a step was skipped, approved or declined in this run"
		// completed is not a CI verdict: it also covers a PR that was closed
		// before its checks finished and can be reopened later.
		case runStatus != types.RunChecksPassed || failed:
			refusal = "the run did not end with passing checks"
		case checksHead != record.Head:
			refusal = "no checks passed at the delivered head"
		case pushedHead != record.Head || reviewedHead != record.Head:
			refusal = "the delivered head was not both reviewed and pushed"
		case settledHead != record.Head:
			refusal = "a finding declined earlier on this branch still stands"
		// This run's review could not know of an answer given after it ended.
		case decidedLater:
			refusal = "a later run on this branch answered a finding"
		case record.PRURL == "":
			refusal = "the run has no pull request"
		}
		if refusal != "" {
			return ProvenanceRecord{}, fmt.Errorf("%w: %s", ErrNoProvenance, refusal)
		}
		if integrationJSON != nil {
			return ProvenanceRecord{}, fmt.Errorf("%w: selected integration destinations are not supported", ErrNoProvenance)
		}
		if seen[name] || status != types.StepStatusCompleted || exitCode == nil || *exitCode != 0 || completed == nil || override != nil || approval != nil || skip != nil || carried != nil {
			return ProvenanceRecord{}, fmt.Errorf("%w: step %s was not completed cleanly in this run", ErrNoProvenance, name)
		}
		seen[name] = true
		// A gate anchored before the step that a repair restarts from keeps its
		// completed row for the old head, so its stamp decides, not its status.
		if name == types.StepReview || name == types.StepTest || name == types.StepDocument || !types.IsCoreStepName(name) {
			var stamp ValidationStamp
			if stampJSON == nil || json.Unmarshal([]byte(*stampJSON), &stamp) != nil || stamp.HeadSHA != record.Head ||
				stamp.Destination == "" || stamp.BaseRef == "" || stamp.BaseSHA == "" || stamp.TrustedConfigSHA == "" || stamp.ConfigDigest == "" ||
				(name == types.StepTest && stamp.EvidenceDigest == "") {
				return ProvenanceRecord{}, fmt.Errorf("%w: %s has no validation stamp for the delivered head", ErrNoProvenance, name)
			}
			record.Steps[name] = stamp
		}
	}
	if err := rows.Err(); err != nil {
		return ProvenanceRecord{}, err
	}
	if len(seen) == 0 {
		return ProvenanceRecord{}, ErrNoProvenance
	}
	for _, name := range types.AllSteps() {
		if !seen[name] {
			return ProvenanceRecord{}, fmt.Errorf("%w: missing %s", ErrNoProvenance, name)
		}
	}
	return record, nil
}
