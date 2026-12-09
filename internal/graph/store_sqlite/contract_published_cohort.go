package store_sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
)

// StoredContractCohort is one actor's last published contract cohort, kept so a
// restarted daemon can reassemble a served (never fresh-by-default) view without
// an in-memory coordinator proof. The row is discovery metadata only: every
// serve re-validates each target key, payload generation, witness vector and
// generation custody against the authoritative tables before opening anything.
type StoredContractCohort struct {
	CohortKey   string
	PublishedAt int64
	Witnesses   []graph.ContractInputWitness
	Targets     []StoredContractCohortTarget

	// witnessesRaw and targetsRaw are the exact stored JSON, captured at load
	// so DeleteContractPublishedCohortIfUnchangedContext can compare-and-delete
	// the row that was read rather than a newer replacement.
	witnessesRaw string
	targetsRaw   string
}

// StoredContractCohortTarget is one published attachment in a cohort: the exact
// immutable winner key plus its payload generation.
type StoredContractCohortTarget struct {
	Key               graph.ContractAttachmentKey
	PayloadGeneration int64
}

// storedCohortWitness and storedCohortTarget are the row's JSON format, with
// explicit names: renaming a field of the graph types must not silently change
// what is stored (a row that no longer decodes would only ever refuse).
type storedCohortWitness struct {
	GenerationID             int64  `json:"generation_id"`
	Found                    bool   `json:"found"`
	RepoPrefix               string `json:"repo_prefix"`
	CheckoutID               string `json:"checkout_id"`
	InputVersion             string `json:"input_version"`
	InputFingerprint         string `json:"input_fingerprint"`
	PreviousInputVersion     string `json:"previous_input_version"`
	PreviousInputFingerprint string `json:"previous_input_fingerprint"`
	Accepted                 bool   `json:"accepted"`
}

type storedCohortTarget struct {
	RepoPrefix        string `json:"repo_prefix"`
	CheckoutID        string `json:"checkout_id"`
	InputVersion      string `json:"input_version"`
	InputFingerprint  string `json:"input_fingerprint"`
	PayloadGeneration int64  `json:"payload_generation"`
}

func encodeCohortWitnesses(in []graph.ContractInputWitness) ([]byte, error) {
	out := make([]storedCohortWitness, 0, len(in))
	for _, w := range in {
		out = append(out, storedCohortWitness{
			GenerationID: w.GenerationID, Found: w.Found,
			RepoPrefix: w.State.RepoPrefix, CheckoutID: w.State.CheckoutID,
			InputVersion: w.State.InputVersion, InputFingerprint: w.State.InputFingerprint,
			PreviousInputVersion: w.State.PreviousInputVersion, PreviousInputFingerprint: w.State.PreviousInputFingerprint,
			Accepted: w.State.Accepted,
		})
	}
	return json.Marshal(out)
}

func decodeCohortWitnesses(data []byte) ([]graph.ContractInputWitness, error) {
	var in []storedCohortWitness
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	out := make([]graph.ContractInputWitness, 0, len(in))
	for _, w := range in {
		out = append(out, graph.ContractInputWitness{GenerationID: w.GenerationID, Found: w.Found, State: graph.ContractInputState{
			RepoPrefix: w.RepoPrefix, CheckoutID: w.CheckoutID,
			InputVersion: w.InputVersion, InputFingerprint: w.InputFingerprint,
			PreviousInputVersion: w.PreviousInputVersion, PreviousInputFingerprint: w.PreviousInputFingerprint,
			Accepted: w.Accepted,
		}})
	}
	return out, nil
}

func encodeCohortTargets(in []StoredContractCohortTarget) ([]byte, error) {
	out := make([]storedCohortTarget, 0, len(in))
	for _, t := range in {
		out = append(out, storedCohortTarget{RepoPrefix: t.Key.RepoPrefix, CheckoutID: t.Key.CheckoutID, InputVersion: t.Key.InputVersion, InputFingerprint: t.Key.InputFingerprint, PayloadGeneration: t.PayloadGeneration})
	}
	return json.Marshal(out)
}

func decodeCohortTargets(data []byte) ([]StoredContractCohortTarget, error) {
	var in []storedCohortTarget
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	out := make([]StoredContractCohortTarget, 0, len(in))
	for _, t := range in {
		out = append(out, StoredContractCohortTarget{Key: graph.ContractAttachmentKey{RepoPrefix: t.RepoPrefix, CheckoutID: t.CheckoutID, InputVersion: t.InputVersion, InputFingerprint: t.InputFingerprint}, PayloadGeneration: t.PayloadGeneration})
	}
	return out, nil
}

const contractPublishedCohortSchemaSQL = `
CREATE TABLE IF NOT EXISTS contract_published_cohorts (
 cohort_key TEXT PRIMARY KEY,
 published_at INTEGER NOT NULL,
 witnesses_json TEXT NOT NULL,
 targets_json TEXT NOT NULL
) WITHOUT ROWID;`

func createContractPublishedCohortTable(tx *sql.Tx) error {
	_, err := tx.Exec(contractPublishedCohortSchemaSQL)
	return err
}

// SaveContractPublishedCohortContext records an actor's latest published cohort,
// replacing any older row for the same cohort key. Cohort composition is
// small (one row per actor), so replacement keeps the table bounded.
func (s *Store) SaveContractPublishedCohortContext(ctx context.Context, cohort StoredContractCohort) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if cohort.CohortKey == "" || len(cohort.Witnesses) == 0 || len(cohort.Targets) == 0 {
		return fmt.Errorf("store: contract cohort persist: empty key, witnesses or targets")
	}
	witnesses, err := encodeCohortWitnesses(cohort.Witnesses)
	if err != nil {
		return fmt.Errorf("store: contract cohort persist witnesses: %w", err)
	}
	targets, err := encodeCohortTargets(cohort.Targets)
	if err != nil {
		return fmt.Errorf("store: contract cohort persist targets: %w", err)
	}
	release, err := s.HoldWriteGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx,
		`INSERT OR REPLACE INTO contract_published_cohorts (cohort_key, published_at, witnesses_json, targets_json) VALUES (?,?,?,?)`,
		cohort.CohortKey, cohort.PublishedAt, string(witnesses), string(targets))
	if err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteContractPublishedCohortIfUnchangedContext removes the row only when it
// still holds exactly the content the caller loaded. A newer publication that
// replaced the row since the read survives, closing the read-prune race where
// an old reader could delete its replacement.
func (s *Store) DeleteContractPublishedCohortIfUnchangedContext(ctx context.Context, cohort *StoredContractCohort) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if cohort == nil || cohort.CohortKey == "" || cohort.witnessesRaw == "" || cohort.targetsRaw == "" {
		return fmt.Errorf("store: contract cohort delete: missing key or loaded content")
	}
	release, err := s.HoldWriteGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM contract_published_cohorts WHERE cohort_key = ? AND witnesses_json = ? AND targets_json = ?`, cohort.CohortKey, cohort.witnessesRaw, cohort.targetsRaw); err != nil {
		return err
	}
	return tx.Commit()
}

// trimContractPublishedCohorts keeps the newest keep rows by publication time.
func (s *Store) trimContractPublishedCohorts(ctx context.Context, keep int) error {
	release, err := s.HoldWriteGate(ctx)
	if err != nil {
		return err
	}
	defer release()
	tx, err := s.beginWriteContext(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM contract_published_cohorts WHERE cohort_key IN (
		SELECT cohort_key FROM contract_published_cohorts ORDER BY published_at DESC, cohort_key LIMIT -1 OFFSET ?)`, keep); err != nil {
		return err
	}
	return tx.Commit()
}

// LatestContractPublishedCohortContext loads the persisted cohort for an exact
// cohort key (checkout plus sorted repository set). (nil, nil) when none.
func (s *Store) LatestContractPublishedCohortContext(ctx context.Context, cohortKey string) (*StoredContractCohort, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var (
		publishedAt   int64
		witnessesJSON string
		targetsJSON   string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT published_at, witnesses_json, targets_json FROM contract_published_cohorts WHERE cohort_key = ?`,
		cohortKey).Scan(&publishedAt, &witnessesJSON, &targetsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cohort StoredContractCohort
	cohort.CohortKey = cohortKey
	cohort.PublishedAt = publishedAt
	cohort.witnessesRaw = witnessesJSON
	cohort.targetsRaw = targetsJSON
	if cohort.Witnesses, err = decodeCohortWitnesses([]byte(witnessesJSON)); err != nil {
		return nil, fmt.Errorf("store: contract cohort load witnesses: %w", err)
	}
	if cohort.Targets, err = decodeCohortTargets([]byte(targetsJSON)); err != nil {
		return nil, fmt.Errorf("store: contract cohort load targets: %w", err)
	}
	if len(cohort.Witnesses) == 0 || len(cohort.Targets) == 0 {
		return nil, fmt.Errorf("store: contract cohort load: empty witnesses or targets")
	}
	return &cohort, nil
}
