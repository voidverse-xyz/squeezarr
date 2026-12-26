package publication

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"squeezarr/v2/internal/config"
)

// A removal first withdraws all selected names into the same held directory.
// The database can then commit the entire scope. Only that durable decision
// authorizes unlinking. Every individual move and unlink has a durable intent.
const (
	RemovalPrepared   = "prepared"
	RemovalMoving     = "withdrawing"
	RemovalCommitted  = "committed"
	RemovalErasing    = "unlinking"
	RemovalClean      = "clean"
	RemovalRestoring  = "restoring"
	RemovalRolledBack = "rolled_back"
)

type RemovalItem struct {
	ResultID string `json:"resultId"`
	Path     string `json:"path"`
	Proof    Proof  `json:"proof"`
}

// An empty ResultID selects all proven adjacent outputs and the source, in
// that order. A single-output selection still pins the unmodified source.
type RemovalPlan struct {
	RootID      string        `json:"rootId"`
	DirectoryID string        `json:"directoryId"`
	Source      string        `json:"source"`
	Original    Proof         `json:"original"`
	ResultID    string        `json:"resultId"`
	Items       []RemovalItem `json:"items"`
	Vacant      []string      `json:"vacant"`
}

type RemovalJournal struct {
	ID    string      `json:"id"`
	Phase string      `json:"phase"`
	Index int         `json:"index"`
	Plan  RemovalPlan `json:"plan"`
}

type Remover struct {
	Root       config.Root
	Controlled bool
	Save       func(context.Context, RemovalJournal) error
}

func (j RemovalJournal) private(i int) string {
	return privateName(j.Plan.Source, j.ID, fmt.Sprintf("remove-%d", i))
}

// RemovalHistory checks evidence even for older and rolled-back journals.
// A retained original or unknown private name excludes deletion entirely.
func (j Journal) RemovalHistory() error {
	if err := j.checkNames(); err != nil {
		return err
	}
	if (j.Phase != Clean && j.Phase != RolledBack) || j.DirectoryID == "" || !validProof(j.Original) ||
		(j.Phase == Clean && !validProof(j.Output)) || (j.Expired && (j.Retention != Retain || j.Phase != Clean)) {
		return ErrConflict
	}
	return nil
}

func validProof(p Proof) bool {
	return p.Identity != "" && p.Stable != "" && p.Bytes > 0 && validHex(p.Digest, 32)
}

func (j RemovalJournal) validate(root config.Root, initial bool) error {
	p := j.Plan
	if !validHex(j.ID, 16) || p.RootID == "" || root.ID != p.RootID || !validPath(p.Source) ||
		len(p.Items) == 0 || j.Index < 0 || j.Index >= len(p.Items) || p.Original.Identity == "" || p.Original.Bytes <= 0 {
		return ErrInvalid
	}
	if !initial && (p.DirectoryID == "" || !validProof(p.Original)) {
		return ErrInvalid
	}
	if p.ResultID != "" && (len(p.Items) != 1 || p.Items[0].ResultID != p.ResultID) {
		return ErrInvalid
	}
	paths := map[string]bool{strings.ToLower(p.Source): true}
	ids := map[string]bool{}
	for i, item := range p.Items {
		if p.ResultID == "" && i == len(p.Items)-1 {
			if item.Path != p.Source || item.ResultID != "" || (initial && item.Proof != p.Original) ||
				(!initial && (!validProof(item.Proof) || item.Proof.Stable != p.Original.Stable || item.Proof.Digest != p.Original.Digest)) {
				return ErrInvalid
			}
			continue
		}
		key := strings.ToLower(item.Path)
		if !validPath(item.Path) || filepath.Dir(item.Path) != filepath.Dir(p.Source) ||
			paths[key] || item.ResultID == "" || ids[item.ResultID] || !validProof(item.Proof) {
			return ErrInvalid
		}
		paths[key], ids[item.ResultID] = true, true
	}
	for _, name := range p.Vacant {
		if filepath.Dir(name) != filepath.Dir(p.Source) || !strings.HasPrefix(filepath.Base(name), ".squeezarr-") {
			return ErrInvalid
		}
	}
	return nil
}

func (r Remover) record(ctx context.Context, j *RemovalJournal, phase string, i int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.Save == nil {
		return ErrInvalid
	}
	next := *j
	next.Plan.Items = slices.Clone(j.Plan.Items)
	next.Phase, next.Index = phase, i
	if err := r.Save(ctx, next); err != nil {
		return err
	}
	j.Phase, j.Index = phase, i
	return nil
}

type removalFiles struct {
	dir     *directory
	guard   *object
	items   []*object
	private []bool
}

func (f *removalFiles) close() {
	f.guard.close()
	for _, item := range f.items {
		item.close()
	}
	f.dir.close()
}

func (f *removalFiles) check(plan RemovalPlan) error {
	if err := f.dir.fresh(); err != nil {
		return err
	}
	if f.guard != nil {
		if err := f.guard.check(f.dir, plan.Source, false); err != nil {
			return err
		}
	}
	for _, name := range plan.Vacant {
		if err := f.dir.vacant(name); err != nil {
			return err
		}
	}
	return nil
}

func (r Remover) open(ctx context.Context, j *RemovalJournal, initial bool) (*removalFiles, error) {
	if !r.Controlled {
		return nil, ErrUncontrolled
	}
	if err := j.validate(r.Root, initial); err != nil {
		return nil, err
	}
	p := &j.Plan
	d, err := openDirectory(r.Root, filepath.Dir(p.Source))
	if err != nil {
		return nil, err
	}
	// SMB publication grants no authority for multi-file destructive removal.
	if d.smb {
		d.close()
		return nil, ErrUnsupported
	}
	if p.DirectoryID != "" && p.DirectoryID != d.id {
		d.close()
		return nil, ErrMountChanged
	}
	p.DirectoryID = d.id
	if err := d.lock(); err != nil {
		d.close()
		return nil, err
	}
	f := &removalFiles{dir: d, items: make([]*object, len(p.Items)), private: make([]bool, len(p.Items))}
	if err := f.pin(ctx, j, initial); err != nil {
		f.close()
		return nil, err
	}
	return f, nil
}

// A fresh catalog entry can have an exact identity but no recorded digest
// yet. Establish it under a read lease during preview and recompute it when
// confirming. The database compares the entire preview before any mutation.
func (d *directory) pinSource(ctx context.Context, name string, want Proof) (*object, error) {
	if want.Digest != "" {
		return d.selectFile(ctx, name, want, true, false)
	}
	file, err := d.open(name, false)
	if err != nil {
		return nil, err
	}
	o := &object{file: file, leased: true}
	if err := lease(file); err != nil {
		o.close()
		return nil, err
	}
	info, err := identify(file)
	if err != nil {
		o.close()
		return nil, err
	}
	if info.Identity != want.Identity || info.Bytes != want.Bytes {
		o.close()
		return nil, ErrChanged
	}
	info.Digest, err = Digest(ctx, file)
	if err != nil {
		o.close()
		return nil, err
	}
	o.proof = info
	if err := o.check(d, name, false); err != nil {
		o.close()
		return nil, err
	}
	return o, nil
}

func (f *removalFiles) pin(ctx context.Context, j *RemovalJournal, initial bool) error {
	p := &j.Plan
	if p.ResultID != "" {
		guard, err := f.dir.pinSource(ctx, p.Source, p.Original)
		if err != nil {
			return err
		}
		f.guard = guard
		p.Original = guard.proof
	}
	for i, item := range p.Items {
		liveMissing, err := f.dir.absent(item.Path)
		if err != nil {
			return err
		}
		privateMissing, err := f.dir.absent(j.private(i))
		if err != nil {
			return err
		}
		if !j.expected(i, liveMissing, privateMissing) {
			return ErrConflict
		}
		if liveMissing && privateMissing {
			continue
		}
		name := item.Path
		if liveMissing {
			name = j.private(i)
		}
		f.private[i] = liveMissing
		moved := j.Index == i && ((j.Phase == RemovalMoving && liveMissing) || (j.Phase == RemovalRestoring && !liveMissing))
		if initial && item.ResultID == "" {
			f.items[i], err = f.dir.pinSource(ctx, name, item.Proof)
		} else {
			f.items[i], err = f.dir.selectFile(ctx, name, item.Proof, true, moved)
		}
		if err != nil {
			return err
		}
		p.Items[i].Proof = f.items[i].proof
		if initial && item.ResultID == "" {
			p.Original = f.items[i].proof
		}
	}
	return f.check(*p)
}

// At most one item can be one syscall ahead of the journal. For a pending
// move exactly one of its two names must exist. Missing both is admissible
// only for a committed unlink whose intent is already durable.
func (j RemovalJournal) expected(i int, liveMissing, privateMissing bool) bool {
	live := !liveMissing && privateMissing
	withdrawn := liveMissing && !privateMissing
	switch j.Phase {
	case RemovalPrepared:
		return live
	case RemovalMoving, RemovalRestoring:
		return (i <= j.Index && withdrawn) || (i >= j.Index && live)
	case RemovalCommitted:
		return withdrawn
	case RemovalErasing:
		return (i >= j.Index && withdrawn) || (i <= j.Index && liveMissing && privateMissing)
	}
	return false
}

func prepareRemoval(plan RemovalPlan) RemovalJournal {
	plan.Items = slices.Clone(plan.Items)
	plan.Vacant = slices.Clone(plan.Vacant)
	return RemovalJournal{ID: newID(), Phase: RemovalPrepared, Plan: plan}
}

// Inspect returns the precise proof to bind to an operator confirmation.
// It acquires all leases, validates the namespace and performs no mutation.
func (r Remover) Inspect(ctx context.Context, plan RemovalPlan) (RemovalPlan, error) {
	j := prepareRemoval(plan)
	files, err := r.open(ctx, &j, true)
	if err != nil {
		return RemovalPlan{}, err
	}
	defer files.close()
	return j.Plan, nil
}

func (r Remover) Remove(ctx context.Context, plan RemovalPlan) (RemovalJournal, error) {
	j := prepareRemoval(plan)
	f, err := r.open(ctx, &j, true)
	if err != nil {
		return j, err
	}
	defer f.close()
	// The first durable record consumes the confirmation, checks the exact
	// scope, and fences competing admission in the same transaction.
	if err := r.record(ctx, &j, RemovalPrepared, 0); err != nil {
		return j, err
	}
	for i, item := range j.Plan.Items {
		if err := r.record(ctx, &j, RemovalMoving, i); err != nil {
			return j, err
		}
		if err := f.check(j.Plan); err != nil {
			return j, err
		}
		if err := f.dir.move(ctx, f.items[i], item.Path, j.private(i)); err != nil {
			return j, err
		}
		j.Plan.Items[i].Proof = f.items[i].proof
	}
	if err := f.check(j.Plan); err != nil {
		return j, err
	}
	for i, item := range j.Plan.Items {
		if err := f.dir.vacant(item.Path); err != nil {
			return j, err
		}
		if err := f.items[i].check(f.dir, j.private(i), false); err != nil {
			return j, err
		}
	}
	if err := r.record(ctx, &j, RemovalCommitted, 0); err != nil {
		return j, err
	}
	err = r.erase(ctx, &j, f)
	return j, err
}

func (r Remover) erase(ctx context.Context, j *RemovalJournal, f *removalFiles) error {
	for i, item := range j.Plan.Items {
		if f.items[i] == nil {
			continue
		}
		if j.Phase != RemovalErasing || i != j.Index {
			if err := r.record(ctx, j, RemovalErasing, i); err != nil {
				return err
			}
		}
		if err := f.check(j.Plan); err != nil {
			return err
		}
		if err := f.dir.vacant(item.Path); err != nil {
			return err
		}
		if err := f.dir.remove(ctx, f.items[i], j.private(i)); err != nil {
			return err
		}
	}
	if err := f.check(j.Plan); err != nil {
		return err
	}
	for i, item := range j.Plan.Items {
		if err := f.dir.vacant(item.Path); err != nil {
			return err
		}
		if err := f.dir.vacant(j.private(i)); err != nil {
			return err
		}
	}
	if err := f.dir.file.Sync(); err != nil {
		return err
	}
	return r.record(ctx, j, RemovalClean, 0)
}

// Reconcile never infers authorization from missing files. Precommit it
// restores exact copies in reverse order. Postcommit it resumes exact cleanup.
func (r Remover) Reconcile(ctx context.Context, j RemovalJournal) (RemovalJournal, error) {
	if j.Phase == RemovalRolledBack || j.Phase == RemovalClean {
		return j, nil
	}
	j.Plan.Items = slices.Clone(j.Plan.Items)
	f, err := r.open(ctx, &j, false)
	if err != nil {
		return j, err
	}
	defer f.close()
	if j.Phase == RemovalCommitted || j.Phase == RemovalErasing {
		err = r.erase(ctx, &j, f)
		return j, err
	}
	for i := len(f.items) - 1; i >= 0; i-- {
		if !f.private[i] {
			continue
		}
		if j.Phase != RemovalRestoring || j.Index != i {
			if err := r.record(ctx, &j, RemovalRestoring, i); err != nil {
				return j, err
			}
		}
		if err := f.check(j.Plan); err != nil {
			return j, err
		}
		if err := f.dir.move(ctx, f.items[i], j.private(i), j.Plan.Items[i].Path); err != nil {
			return j, err
		}
		j.Plan.Items[i].Proof = f.items[i].proof
	}
	if err := f.check(j.Plan); err != nil {
		return j, err
	}
	for i, item := range j.Plan.Items {
		if err := f.items[i].check(f.dir, item.Path, false); err != nil {
			return j, err
		}
		if err := f.dir.vacant(j.private(i)); err != nil {
			return j, err
		}
	}
	if err := f.dir.file.Sync(); err != nil {
		return j, err
	}
	err = r.record(ctx, &j, RemovalRolledBack, 0)
	return j, err
}
