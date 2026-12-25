package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"reflect"
	"strings"
	"time"

	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/publication"
)

type DeleteScope struct {
	FileID       string       `json:"fileId"`
	ResultID     string       `json:"resultId"`
	Revision     int64        `json:"revision"`
	Confirmation string       `json:"confirmation"`
	ExpiresAt    int64        `json:"expiresAt"`
	Items        []DeleteItem `json:"items"`
}

type DeleteItem struct {
	Role     string `json:"role"`
	ResultID string `json:"resultId"`
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes,string"`
}

const (
	confirmationTTL = 5 * time.Minute
	// A timely operator confirmation can require a long second digest pass.
	// This is bounded by the same deadline as the authenticated HTTP command.
	removalRecheckLimit = 6 * time.Hour
)

type removalSelection struct {
	fileID     string
	resultID   string
	revision   int64
	generation int64
	epoch      int64
	admission  int64
	plan       publication.RemovalPlan
}

// A session only saves the journal for this file and this exact admission.
// It never authorizes deletion on the strength of a pathname supplied by a
// browser. After a crash only an existing, unsettled journal can be reopened.
type RemovalSession struct {
	store       *Store
	selection   removalSelection
	tokenHash   string
	confirmedAt int64
	previous    string
	digest      string
	id          string
	recovering  bool
}

func (p *RemovalSession) Plan() publication.RemovalPlan { return p.selection.plan }

func (s *Store) SelectRemoval(ctx context.Context, fileID, resultID string, revision int64, confirmation string) (*RemovalSession, error) {
	if s.ReviewOnly() {
		return nil, ErrHeld
	}
	if fileID == "" || revision <= 0 || len(fileID) > 128 || len(resultID) > 128 || len(confirmation) > 128 {
		return nil, ErrConflict
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	p := &RemovalSession{store: s}
	if confirmation != "" {
		p.tokenHash = fingerprint(confirmation)
		p.confirmedAt = s.now()
		var valid bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM removal_previews
   WHERE token_hash=? AND file_id=? AND result_id=? AND revision=? AND expires_at>?)`,
			p.tokenHash, fileID, resultID, revision, p.confirmedAt).Scan(&valid)
		if err != nil {
			return nil, err
		}
		if !valid {
			return nil, ErrConflict
		}
	}
	p.selection, err = selectRemoval(ctx, tx, fileID, resultID, revision)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func selectRemoval(ctx context.Context, tx *sql.Tx, fileID, resultID string, revision int64) (removalSelection, error) {
	selection := removalSelection{fileID: fileID, resultID: resultID, revision: revision}
	plan := &selection.plan
	plan.ResultID = resultID
	var paused, ready, busy, imported bool
	var current int64
	err := tx.QueryRowContext(ctx, `SELECT f.revision,f.generation,f.root_id,f.path,f.identity,f.bytes,
  coalesce(json_extract(f.facts,'$.digest'),''),r.epoch,s.admission,s.paused,
  (`+readyRoot+` AND NOT EXISTS(SELECT 1 FROM roots peer
   WHERE peer.active AND peer.storage_group=r.storage_group AND peer.trial)),
  EXISTS(SELECT 1 FROM jobs WHERE finished_at=0 AND (file_id=f.id OR (root_id=f.root_id AND status='running')))
  OR EXISTS(SELECT 1 FROM publications WHERE file_id=f.id AND (settled_at=0 OR needs_review))
  OR EXISTS(SELECT 1 FROM removals WHERE file_id=f.id AND settled_at=0),
  EXISTS(SELECT 1 FROM legacy_import)
  FROM files f JOIN roots r ON r.id=f.root_id CROSS JOIN settings s
  WHERE f.id=? AND f.removed_at=0`, fileID).Scan(&current, &selection.generation, &plan.RootID,
		&plan.Source, &plan.Original.Identity, &plan.Original.Bytes, &plan.Original.Digest,
		&selection.epoch, &selection.admission, &paused, &ready, &busy, &imported)
	if errors.Is(err, sql.ErrNoRows) {
		return selection, ErrMissing
	}
	if err != nil {
		return selection, err
	}
	if imported || !paused || !ready {
		return selection, ErrHeld
	}
	if busy {
		return selection, ErrPending
	}
	if current != revision || plan.Original.Identity == "" || strings.HasPrefix(plan.Original.Identity, "legacy-") || plan.Original.Bytes <= 0 {
		return selection, ErrConflict
	}
	if err := inventory(ctx, tx, fileID, plan); err != nil {
		return selection, err
	}
	return selection, nil
}

type trackedOutput struct {
	path, identity string
	bytes          int64
}

// Require a one-to-one link between active reservations, results and clean
// publications. An unknown artifact blocks even a narrower output request.
func inventory(ctx context.Context, tx *sql.Tx, fileID string, plan *publication.RemovalPlan) error {
	var artifacts, results, records int
	err := tx.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM artifacts WHERE file_id=? AND released_at=0),
  (SELECT count(*) FROM results WHERE file_id=? AND path!='' AND status!='replaced' AND removed_at=0 AND reversed_at=0),
  (SELECT count(*) FROM publications WHERE file_id=? AND reversed_by='')`, fileID, fileID, fileID).Scan(&artifacts, &results, &records)
	if err != nil {
		return err
	}
	if artifacts != results {
		return ErrConflict
	}
	var ambiguous bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
  SELECT 1 FROM publications old WHERE old.file_id=? AND old.reversed_by!=''
   AND NOT EXISTS(SELECT 1 FROM publications undo WHERE undo.id=old.reversed_by
    AND undo.file_id=old.file_id AND undo.committed_at>0 AND undo.settled_at>0
    AND json_extract(undo.journal,'$.reverses')=old.id)
 )`, fileID).Scan(&ambiguous)
	if err != nil {
		return err
	}
	if ambiguous {
		return ErrConflict
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.path,a.identity,h.output_bytes
   FROM artifacts a JOIN results h ON h.id=a.id AND h.file_id=a.file_id AND h.path=a.path
   JOIN publications p ON p.id=h.id AND p.job_id=h.job_id AND p.file_id=h.file_id
   WHERE a.file_id=? AND a.root_id=? AND a.role='adjacent' AND a.released_at=0
    AND h.status IN ('transcoded','rejected') AND h.reversed_at=0 AND h.removed_at=0`, fileID, plan.RootID)
	if err != nil {
		return err
	}
	defer rows.Close()
	active := map[string]trackedOutput{}
	for rows.Next() {
		var id string
		var output trackedOutput
		if err := rows.Scan(&id, &output.path, &output.identity, &output.bytes); err != nil {
			return err
		}
		active[id] = output
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(active) != artifacts {
		return ErrConflict
	}

	journals, err := tx.QueryContext(ctx, publicationQuery+" WHERE p.file_id=? AND p.reversed_by='' ORDER BY p.id", fileID)
	if err != nil {
		return err
	}
	defer journals.Close()
	for journals.Next() {
		record, err := readPublication(journals)
		if err != nil {
			return err
		}
		records--
		j := record.Journal
		if !record.Settled || j.HasBackup() {
			return ErrPending
		}
		if err := j.RemovalHistory(); err != nil {
			return ErrConflict
		}
		if j.RootID != plan.RootID || j.Source != plan.Source || j.DirectoryID == "" ||
			(plan.DirectoryID != "" && plan.DirectoryID != j.DirectoryID) {
			return ErrConflict
		}
		plan.DirectoryID = j.DirectoryID
		plan.Vacant = append(plan.Vacant, j.Stage)
		if j.Backup != "" {
			plan.Vacant = append(plan.Vacant, j.Backup)
		}
		for _, proof := range []publication.Proof{j.Original, j.Output} {
			if proof.Identity != plan.Original.Identity {
				continue
			}
			if plan.Original.Bytes != proof.Bytes || (plan.Original.Digest != "" && plan.Original.Digest != proof.Digest) {
				return ErrConflict
			}
			plan.Original = proof
		}
		if j.Phase == publication.RolledBack || j.Mode == media.Overwrite {
			continue
		}
		output, ok := active[j.ID]
		if !ok {
			// A completed adjacent publication may disappear from the active set
			// only through an independently settled removal of that exact result.
			var removed bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(
    SELECT 1 FROM results h JOIN artifacts a ON h.id=a.id AND h.file_id=a.file_id
     JOIN removals d ON d.result_id=h.id AND d.file_id=h.file_id
     WHERE h.id=? AND h.file_id=? AND a.path=? AND h.path=a.path AND h.removed_at>0
      AND a.released_at>0 AND d.committed_at>0 AND d.settled_at>0 AND d.phase=?
   )`, j.ID, fileID, j.Destination, publication.RemovalClean).Scan(&removed)
			if err != nil {
				return err
			}
			if !removed {
				return ErrConflict
			}
			continue
		}
		if j.Mode != media.Adjacent || j.Destination != output.path || j.Output.Identity != output.identity || j.Output.Bytes != output.bytes {
			return ErrConflict
		}
		if plan.ResultID == "" || plan.ResultID == j.ID {
			plan.Items = append(plan.Items, publication.RemovalItem{ResultID: j.ID, Path: output.path, Proof: j.Output})
		}
		delete(active, j.ID)
	}
	if err := journals.Err(); err != nil {
		return err
	}
	if len(active) != 0 || records != 0 {
		return ErrConflict
	}
	if plan.ResultID == "" {
		plan.Items = append(plan.Items, publication.RemovalItem{Path: plan.Source, Proof: plan.Original})
	} else if len(plan.Items) != 1 {
		return ErrMissing
	}
	return nil
}

func (p *RemovalSession) current(ctx context.Context, tx *sql.Tx) error {
	selected := p.selection
	fresh, err := selectRemoval(ctx, tx, selected.fileID, selected.resultID, selected.revision)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(fresh, selected) {
		return ErrConflict
	}
	return nil
}

func removalDigest(plan publication.RemovalPlan) string {
	raw, _ := json.Marshal(plan)
	return fingerprint(string(raw))
}

// Preview is recorded only after all files could be opened and verified.
// No token is logged or stored in the clear. Pausing again, changing the root
// epoch or altering any selected name, identity or digest invalidates it.
func (p *RemovalSession) Preview(ctx context.Context, plan publication.RemovalPlan, virtual string) (DeleteScope, error) {
	s, a := p.store, p.selection
	if p.recovering || p.tokenHash != "" || plan.Source != a.plan.Source || plan.ResultID != a.resultID || len(plan.Items) != len(a.plan.Items) {
		return DeleteScope{}, ErrConflict
	}
	scope := DeleteScope{FileID: a.fileID, ResultID: a.resultID, Revision: a.revision, Confirmation: ID(), ExpiresAt: s.now() + confirmationTTL.Milliseconds()}
	for _, item := range plan.Items {
		role := "output"
		if item.ResultID == "" {
			role = "source"
		}
		scope.Items = append(scope.Items, DeleteItem{Role: role, ResultID: item.ResultID, Path: path.Join(virtual, item.Path), Bytes: item.Proof.Bytes})
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := p.current(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM removal_previews WHERE expires_at<=? OR file_id=?", s.now()-removalRecheckLimit.Milliseconds(), a.fileID); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO removal_previews(token_hash,file_id,result_id,revision,generation,epoch,admission,manifest,expires_at)
   VALUES(?,?,?,?,?,?,?,?,?)`, fingerprint(scope.Confirmation), a.fileID, a.resultID, a.revision, a.generation, a.epoch, a.admission, removalDigest(plan), scope.ExpiresAt)
		return err
	})
	if err != nil {
		return DeleteScope{}, err
	}
	return scope, nil
}

// Save is the durable boundary for each individual filesystem operation.
func (p *RemovalSession) Save(ctx context.Context, j publication.RemovalJournal) error {
	s, a := p.store, p.selection
	if j.ID == "" || j.Plan.RootID != a.plan.RootID || j.Plan.Source != a.plan.Source || j.Plan.ResultID != a.resultID {
		return ErrConflict
	}
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	raw := string(data)
	digest := fingerprint(raw)
	err = s.write(ctx, func(tx *sql.Tx) error {
		if p.previous == "" {
			elapsed := s.now() - p.confirmedAt
			if j.Phase != publication.RemovalPrepared || p.tokenHash == "" || elapsed < 0 || elapsed > removalRecheckLimit.Milliseconds() {
				return ErrConflict
			}
			if err := p.current(ctx, tx); err != nil {
				return err
			}
			if err := changed(tx.Exec(`DELETE FROM removal_previews WHERE token_hash=? AND file_id=? AND result_id=?
    AND revision=? AND generation=? AND epoch=? AND admission=? AND manifest=? AND expires_at>?`,
				p.tokenHash, a.fileID, a.resultID, a.revision, a.generation, a.epoch, a.admission, removalDigest(j.Plan), p.confirmedAt)); err != nil {
				return err
			}
			_, err := tx.Exec(`INSERT INTO removals(id,file_id,root_id,source,result_id,revision,generation,phase,journal,journal_hash,created_at)
    VALUES(?,?,?,?,?,?,?,?,?,?,?)`, j.ID, a.fileID, j.Plan.RootID, j.Plan.Source, a.resultID, a.revision, a.generation, j.Phase, raw, digest, s.now())
			return err
		}
		if p.id != j.ID {
			return ErrConflict
		}
		if p.recovering {
			// The durable decision fixes the direction. Recovery may restore
			// precommit names or finish a committed cleanup, never start a
			// new withdrawal or commit an interrupted selection.
			if p.previous == publication.RemovalCommitted || p.previous == publication.RemovalErasing {
				if j.Phase != publication.RemovalErasing && j.Phase != publication.RemovalClean {
					return ErrConflict
				}
			} else if j.Phase != publication.RemovalRestoring && j.Phase != publication.RemovalRolledBack {
				return ErrConflict
			}
		}
		if p.recovering || j.Phase == publication.RemovalMoving || j.Phase == publication.RemovalCommitted || j.Phase == publication.RemovalErasing {
			if err := p.authorized(ctx, tx); err != nil {
				return err
			}
		}
		if err := changed(tx.Exec(`UPDATE removals SET phase=?,journal=?,journal_hash=?
    WHERE id=? AND file_id=? AND phase=? AND journal_hash=? AND settled_at=0 AND needs_review=0`,
			j.Phase, raw, digest, p.id, a.fileID, p.previous, p.digest)); err != nil {
			return err
		}
		switch j.Phase {
		case publication.RemovalCommitted:
			return p.commit(tx, j)
		case publication.RemovalClean:
			return p.clean(tx, j)
		case publication.RemovalMoving, publication.RemovalErasing, publication.RemovalRestoring:
			return nil
		case publication.RemovalRolledBack:
			return p.restore(ctx, tx, j)
		default:
			return ErrConflict
		}
	})
	if err == nil {
		p.id, p.previous, p.digest = j.ID, j.Phase, digest
	}
	return err
}

// AuthorizeRecovery checks fresh group health before the very first
// filesystem operation, even if an unlink intent is already durable.
func (p *RemovalSession) AuthorizeRecovery(ctx context.Context) error {
	if !p.recovering {
		return ErrConflict
	}
	tx, err := p.store.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return p.authorized(ctx, tx)
}

func (p *RemovalSession) authorized(ctx context.Context, tx *sql.Tx) error {
	a := p.selection
	// Trial work cannot run until startup reconciliation finishes. Permit
	// that one exception only for the exact existing journal after every
	// active root in its group has passed the normal health checks.
	var ready bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM roots r CROSS JOIN settings s
   WHERE r.id=? AND r.epoch=? AND s.paused AND s.admission=?
    AND ((? AND r.reconciling) OR (NOT r.reconciling AND NOT EXISTS(
        SELECT 1 FROM roots peer WHERE peer.active AND peer.storage_group=r.storage_group AND peer.trial)))
    AND `+healthyGroup+`)`,
		a.plan.RootID, a.epoch, a.admission, p.recovering).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready || p.store.ReviewOnly() {
		return ErrHeld
	}
	if p.recovering {
		var current bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM removals d JOIN files f ON f.id=d.file_id
    WHERE d.id=? AND d.phase=? AND d.journal_hash=? AND d.settled_at=0 AND d.needs_review=0
      AND d.file_id=? AND d.root_id=? AND d.source=? AND d.result_id=?
      AND d.revision=? AND d.generation=? AND (d.committed_at>0)=?
      AND f.root_id=d.root_id AND f.path=d.source AND f.identity=? AND f.bytes=?
      AND f.revision=d.revision+(d.committed_at>0)
      AND f.generation=d.generation+(d.committed_at>0 AND d.result_id='')
      AND (f.removed_at>0)=(d.committed_at>0 AND d.result_id=''))`,
			p.id, p.previous, p.digest, a.fileID, a.plan.RootID, a.plan.Source, a.resultID,
			a.revision, a.generation, p.previous == publication.RemovalCommitted || p.previous == publication.RemovalErasing,
			a.plan.Original.Identity, a.plan.Original.Bytes).Scan(&current)
		if err != nil {
			return err
		}
		if !current {
			return ErrConflict
		}
	}
	return nil
}

func (p *RemovalSession) commit(tx *sql.Tx, j publication.RemovalJournal) error {
	s, a := p.store, p.selection
	now := s.now()
	if err := changed(tx.Exec("UPDATE removals SET committed_at=? WHERE id=? AND committed_at=0", now, j.ID)); err != nil {
		return err
	}
	for _, item := range j.Plan.Items {
		if item.ResultID == "" {
			continue
		}
		if err := changed(tx.Exec(`UPDATE results SET removed_at=? WHERE id=? AND file_id=? AND path=? AND removed_at=0
   AND reversed_at=0 AND status IN ('transcoded','rejected')`, now, item.ResultID, a.fileID, item.Path)); err != nil {
			return err
		}
	}
	if a.resultID == "" {
		if err := changed(tx.Exec(`UPDATE files SET removed_at=?,removed_path=path,status='stopped',reason='deleted',
   revision=revision+1,generation=generation+1 WHERE id=? AND revision=? AND generation=? AND removed_at=0`,
			now, a.fileID, a.revision, a.generation)); err != nil {
			return err
		}
	} else {
		if err := changed(tx.Exec(`UPDATE files SET revision=revision+1,reason='output_deleted',
   status=CASE WHEN status='transcoded' AND NOT EXISTS(
    SELECT 1 FROM results WHERE file_id=? AND status='transcoded' AND removed_at=0 AND reversed_at=0
   ) THEN 'stopped' ELSE status END
   WHERE id=? AND revision=? AND generation=? AND removed_at=0`, a.fileID, a.fileID, a.revision, a.generation)); err != nil {
			return err
		}
	}
	return s.event(tx, "info", "removal_committed", a.plan.RootID, a.fileID)
}

func (p *RemovalSession) clean(tx *sql.Tx, j publication.RemovalJournal) error {
	s, a := p.store, p.selection
	now := s.now()
	if err := changed(tx.Exec("UPDATE removals SET settled_at=? WHERE id=? AND committed_at>0 AND settled_at=0", now, j.ID)); err != nil {
		return err
	}
	for _, item := range j.Plan.Items {
		if item.ResultID == "" {
			continue
		}
		if err := changed(tx.Exec(`UPDATE artifacts SET released_at=? WHERE id=? AND file_id=? AND path=?
   AND role='adjacent' AND released_at=0`, now, item.ResultID, a.fileID, item.Path)); err != nil {
			return err
		}
	}
	if a.resultID == "" {
		tombstone := ".squeezarr-removed/" + fingerprint(a.fileID)
		if err := changed(tx.Exec("UPDATE files SET path=? WHERE id=? AND path=? AND removed_at>0",
			tombstone, a.fileID, a.plan.Source)); err != nil {
			return err
		}
	}
	return s.event(tx, "info", "removal_complete", a.plan.RootID, a.fileID)
}

// Restoring a name can change ctime. Preserve digest and stable identity
// while refreshing only the known objects that actually moved.
func (p *RemovalSession) restore(ctx context.Context, tx *sql.Tx, j publication.RemovalJournal) error {
	s, a := p.store, p.selection
	if err := changed(tx.Exec("UPDATE removals SET settled_at=? WHERE id=? AND committed_at=0 AND settled_at=0", s.now(), j.ID)); err != nil {
		return err
	}
	restored := j.Plan.Original
	if a.resultID == "" {
		restored = j.Plan.Items[len(j.Plan.Items)-1].Proof
	}
	for _, item := range j.Plan.Items {
		if item.ResultID == "" {
			continue
		}
		prior, err := readPublication(tx.QueryRowContext(ctx, publicationQuery+" WHERE p.id=? AND p.file_id=?", item.ResultID, a.fileID))
		if err != nil {
			return err
		}
		known := prior.Journal
		if known.Mode != media.Adjacent || known.Destination != item.Path || known.Phase != publication.Clean ||
			known.Output.Stable != item.Proof.Stable || known.Output.Digest != item.Proof.Digest {
			return ErrConflict
		}
		if err := changed(tx.Exec(`UPDATE artifacts SET identity=? WHERE id=? AND file_id=? AND identity=?
    AND role='adjacent' AND released_at=0`, item.Proof.Identity, item.ResultID, a.fileID, known.Output.Identity)); err != nil {
			return err
		}
		known.Output = item.Proof
		if known.Original.Identity == j.Plan.Original.Identity {
			// Preserve exact replacement eligibility when this restoration
			// moved the same source a previous adjacent result was made from.
			if known.Original.Stable != restored.Stable || known.Original.Digest != restored.Digest {
				return ErrConflict
			}
			known.Original = restored
		}
		data, err := json.Marshal(known)
		if err != nil {
			return err
		}
		if err := changed(tx.Exec("UPDATE publications SET journal=?,journal_hash=? WHERE id=? AND settled_at>0",
			string(data), fingerprint(string(data)), known.ID)); err != nil {
			return err
		}
	}
	if err := changed(tx.Exec(`UPDATE files SET identity=?,revision=revision+1
  WHERE id=? AND revision=? AND generation=? AND removed_at=0`, restored.Identity, a.fileID, a.revision, a.generation)); err != nil {
		return err
	}
	return s.event(tx, "warn", "removal_rolled_back", a.plan.RootID, a.fileID)
}

func (s *Store) PendingRemovals(ctx context.Context, group, after string) ([]string, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT d.id FROM removals d JOIN roots r ON r.id=d.root_id
  WHERE r.storage_group=? AND d.settled_at=0 AND d.needs_review=0
  AND d.id>? ORDER BY d.id LIMIT 64`, group, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// InterruptedRemoval checks the independent SQL decision before trusting
// any journal instruction. An inconsistent record can only enter review.
func (s *Store) InterruptedRemoval(ctx context.Context, id string) (*RemovalSession, publication.RemovalJournal, error) {
	if s.ReviewOnly() {
		return nil, publication.RemovalJournal{}, ErrHeld
	}
	p := &RemovalSession{store: s, id: id, recovering: true}
	var j publication.RemovalJournal
	var raw, root, source string
	var committed, paused, active bool
	a := &p.selection
	err := s.reader.QueryRowContext(ctx, `SELECT d.file_id,d.root_id,d.source,d.result_id,d.revision,d.generation,
  d.phase,d.journal,d.journal_hash,d.committed_at>0,r.epoch,s.admission,s.paused,
  r.active AND r.held_reason='' AND (r.reconciling OR r.trial=0) AND f.root_id=d.root_id AND f.path=d.source
  AND f.revision=d.revision+(d.committed_at>0)
  AND f.generation=d.generation+(d.committed_at>0 AND d.result_id='')
  AND (f.removed_at>0)=(d.committed_at>0 AND d.result_id='')
  AND NOT EXISTS(SELECT 1 FROM publications WHERE file_id=f.id AND settled_at=0)
  AND NOT EXISTS(SELECT 1 FROM jobs WHERE file_id=f.id AND finished_at=0)
  FROM removals d JOIN files f ON f.id=d.file_id JOIN roots r ON r.id=d.root_id CROSS JOIN settings s
  WHERE d.id=? AND d.settled_at=0 AND d.needs_review=0`, id).Scan(&a.fileID, &root, &source, &a.resultID, &a.revision,
		&a.generation, &p.previous, &raw, &p.digest, &committed, &a.epoch, &a.admission, &paused, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, j, ErrMissing
	}
	if err != nil {
		return nil, j, err
	}
	if !paused || !active {
		return nil, j, ErrHeld
	}
	if p.digest != fingerprint(raw) || json.Unmarshal([]byte(raw), &j) != nil ||
		j.ID != id || j.Phase != p.previous || j.Plan.RootID != root || j.Plan.Source != source || j.Plan.ResultID != a.resultID ||
		j.Phase == publication.RemovalClean || j.Phase == publication.RemovalRolledBack ||
		committed != (j.Phase == publication.RemovalCommitted || j.Phase == publication.RemovalErasing) {
		return nil, j, ErrConflict
	}
	a.plan = j.Plan
	return p, j, nil
}

func (s *Store) RequireRemovalReview(ctx context.Context, id string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		var rootID, fileID string
		err := tx.QueryRowContext(ctx, `UPDATE removals SET needs_review=1 WHERE id=? AND settled_at=0
    RETURNING root_id,file_id`, id).Scan(&rootID, &fileID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.hold(tx, rootID, "removal_recovery"); err != nil {
			return err
		}
		return s.event(tx, "error", "removal_review_required", rootID, fileID)
	})
}
