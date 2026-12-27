package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/kunchenguid/no-mistakes/internal/types"
)

// BeginProvenance distinguishes runs that record waivers from legacy runs.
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

// ProvenanceRecord contains the local half of an exact-head check. A publisher
// still has to bind it to a live PR and its configured GitHub repository.
type ProvenanceRecord struct {
	Head, PRURL, RemoteURL string
	Steps                  map[types.StepName]ValidationStamp
}

var ErrNoProvenance = errors.New("no eligible clean native pipeline record")

func (d *DB) ReadProvenance(ctx context.Context, runID string) (ProvenanceRecord, error) {
	// One statement keeps the run and all of its evidence on the same SQLite snapshot.
	rows, err := d.sql.QueryContext(ctx, `SELECT r.head_sha, r.pr_url, repos.upstream_url, r.integration_destination,
		s.step_name, s.status, s.exit_code, s.completed_at, s.override_reason, s.approval_reason, s.skip_reason,
		s.carried_from, s.validation_stamp
		FROM runs r JOIN repos ON repos.id = r.repo_id JOIN step_results s ON s.run_id = r.id
		WHERE r.id = ? AND r.provenance_waived = 0 AND r.error IS NULL
		AND (r.status = 'completed' OR (r.status = 'checks_passed' AND r.ci_released_at IS NOT NULL))
		AND r.last_pushed_sha = r.head_sha AND r.review_approved_head_sha = r.head_sha AND r.pr_url IS NOT NULL`, runID)
	if err != nil {
		return ProvenanceRecord{}, err
	}
	defer rows.Close()
	record := ProvenanceRecord{Steps: make(map[types.StepName]ValidationStamp)}
	seen := make(map[types.StepName]bool)
	for rows.Next() {
		var integrationJSON, stampJSON, override, approval, skip, carried *string
		var exitCode *int
		var completed *int64
		var name types.StepName
		var status types.StepStatus
		if err := rows.Scan(&record.Head, &record.PRURL, &record.RemoteURL, &integrationJSON,
			&name, &status, &exitCode, &completed, &override, &approval, &skip, &carried, &stampJSON); err != nil {
			return ProvenanceRecord{}, err
		}
		if integrationJSON != nil {
			return ProvenanceRecord{}, fmt.Errorf("%w: selected integration destinations are not supported", ErrNoProvenance)
		}
		if seen[name] || status != types.StepStatusCompleted || exitCode == nil || *exitCode != 0 || completed == nil || override != nil || approval != nil || skip != nil || carried != nil {
			return ProvenanceRecord{}, fmt.Errorf("%w: step %s was not completed cleanly in this run", ErrNoProvenance, name)
		}
		seen[name] = true
		switch name {
		case types.StepReview, types.StepTest, types.StepDocument:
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
	for _, name := range []types.StepName{types.StepIntent, types.StepRebase, types.StepReview, types.StepTest, types.StepDocument, types.StepLint, types.StepPush, types.StepPR, types.StepCI} {
		if !seen[name] {
			return ProvenanceRecord{}, fmt.Errorf("%w: missing %s", ErrNoProvenance, name)
		}
	}
	return record, nil
}
