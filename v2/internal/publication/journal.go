// Package publication installs monitor-verified media without replacing an
// occupied name. The monitor owns admission, verification and durable storage.
// One source has one owner until the journal reaches a terminal phase.
package publication

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

const (
	Retain = "retain"
	Zero   = "zero"

	Reserved       = "reserved"
	Uploading      = "uploading"
	Staged         = "staged"
	Claimed        = "claimed"
	MovingOriginal = "moving_original"
	BackedUp       = "backed_up"
	Promoting      = "promoting"
	Published      = "published"
	Committed      = "committed"
	RemovingBackup = "removing_backup"
	Clean          = "clean"
	RemovingStage  = "removing_stage"
	Withdrawing    = "withdrawing"
	Restoring      = "restoring"
	RolledBack     = "rolled_back"
)

var (
	ErrInvalid  = errors.New("invalid publication request or journal")
	ErrConflict = errors.New("unrecognized publication state, preserve all copies for review")
	ErrChanged  = errors.New("publication content or identity changed")
	// ErrMountChanged requires manual review, even when the path and marker
	// look familiar after a container recreation or a mount namespace change.
	ErrMountChanged = fmt.Errorf("%w: parent or mount identity changed", ErrConflict)
	ErrUnsupported  = errors.New("unsupported publication filesystem")
	ErrUncontrolled = errors.New("overwrite requires an exclusively managed directory")
	ErrBusy         = errors.New("publication directory or media has a competing writer")
	ErrLease        = errors.New("publication requires file ownership and Linux read leases")
)

// Save must synchronously persist the complete journal or return an error.
// At Claimed it must atomically check cancellation and acquire the commit
// gate. At Committed it must save the job, file version and outcome in the
// same transaction. Reload the durable journal after any ambiguous error.
//
// Controlled is an operator assertion that *namespace* writers cooperate
// with the monitor. Linux leases exclude content writers but cannot prevent
// another process from renaming directory entries. Never infer this flag
// from a successful probe or from filesystem permissions alone.
type Publisher struct {
	OnLease    func(context.Context, LeaseEvent)
	Root       config.Root
	Controlled bool
	Save       func(context.Context, Journal) error
	Reserved   func(context.Context, Journal) (bool, error)
}

type Request struct {
	Source       string
	Identity     string
	SourceDigest string
	OutputDigest string
	Verified     *media.Facts
	Plan         media.Plan
	Retention    string
}

// Identity includes ctime for exact comparisons. A successful rename can
// change ctime, so Stable also records the inode, size, mtime and permissions
// independently of it. Digest is SHA-256 of all bytes in lowercase hex.
type Proof struct {
	Identity string `json:"identity"`
	Stable   string `json:"stable"`
	Digest   string `json:"digest"`
	Bytes    int64  `json:"bytes,string"`
}

type Journal struct {
	ID          string `json:"id"`
	RootID      string `json:"rootId"`
	DirectoryID string `json:"directoryId"`
	Mode        string `json:"mode"`
	Phase       string `json:"phase"`
	Retention   string `json:"retention"`
	Source      string `json:"source"`
	Stage       string `json:"stage"`
	Destination string `json:"destination"`
	Backup      string `json:"backup,omitempty"`
	Original    Proof  `json:"original"`
	Output      Proof  `json:"output"`
	Reverses    string `json:"reverses,omitempty"`
	Expired     bool   `json:"expired,omitempty"`
	Prefix      string `json:"prefix,omitempty"`
	Suffix      string `json:"suffix,omitempty"`
	Extension   string `json:"extension"`
	Number      int    `json:"number,omitempty"`
}

// HasBackup reports the terminal retention state recorded in this journal.
// A later committed reversal supersedes the previous journal by Reverses ID.
// The caller must check for that relationship in its transaction.
func (j Journal) HasBackup() bool {
	return j.Phase == Clean && j.Mode == media.Overwrite && j.Retention == Retain && !j.Expired
}

func (p Publisher) record(ctx context.Context, j *Journal, phase string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.Save == nil {
		return ErrInvalid
	}
	next := *j
	next.Phase = phase
	if err := p.Save(ctx, next); err != nil {
		return err
	}
	*j = next
	return nil
}

func validHex(value string, size int) bool {
	if len(value) != size*2 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validPath(name string) bool {
	return filepath.IsLocal(name) && name != "." && filepath.Clean(name) == name && !storage.Reserved(name) &&
		utf8.ValidString(name) && !strings.Contains(name, "\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func validAffix(value string) bool {
	return len(value) <= 128 && utf8.ValidString(value) && !strings.ContainsAny(value, "/\\:") &&
		!strings.Contains(value, "..") && strings.IndexFunc(value, unicode.IsControl) < 0
}

func privateName(source, id, kind string) string {
	return filepath.Join(filepath.Dir(source), ".squeezarr-"+id+"."+kind)
}

const maxCopies = 4096

func (j Journal) target() string {
	if j.Mode == media.Overwrite {
		return j.Source
	}
	base := filepath.Base(j.Source)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	number := ""
	if j.Number > 0 {
		number = fmt.Sprintf(".%d", j.Number)
	}
	return filepath.Join(filepath.Dir(j.Source), j.Prefix+stem+j.Suffix+number+"."+j.Extension)
}

func (j Journal) checkNames() error {
	if !validHex(j.ID, 16) || !validPath(j.Source) || !validPath(j.Destination) ||
		!validAffix(j.Prefix) || !validAffix(j.Suffix) || j.Number < 0 || j.Number >= maxCopies ||
		j.Extension != strings.ToLower(j.Extension) || strings.HasPrefix(j.Extension, ".") {
		return ErrInvalid
	}
	if _, err := media.Muxer(j.Extension); err != nil || j.Destination != j.target() || len(filepath.Base(j.Destination)) > 255 {
		return ErrInvalid
	}
	stage := privateName(j.Source, j.ID, "stage")
	switch j.Mode {
	case media.Overwrite:
		if j.Backup != privateName(j.Source, j.ID, "backup") || j.Number != 0 || j.Prefix != "" || j.Suffix != "" ||
			(j.Retention != Retain && j.Retention != Zero) || !strings.EqualFold(filepath.Ext(j.Source), "."+j.Extension) {
			return ErrInvalid
		}
		if j.Reverses != "" {
			if !validHex(j.Reverses, 16) || j.ID == j.Reverses || j.Retention != Retain {
				return ErrInvalid
			}
			stage = privateName(j.Source, j.Reverses, "backup")
		}
	case media.Adjacent:
		if j.Backup != "" || j.Reverses != "" || j.Retention != "" || strings.EqualFold(j.Destination, j.Source) {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	if j.Stage != stage {
		return ErrInvalid
	}
	return nil
}

func (p Publisher) validate(j Journal) error {
	if p.Save == nil || j.RootID == "" || j.RootID != p.Root.ID || j.DirectoryID == "" ||
		j.Original.Identity == "" || j.Original.Stable == "" || j.Original.Bytes <= 0 || !validHex(j.Original.Digest, 32) ||
		j.Output.Bytes <= 0 || !validHex(j.Output.Digest, 32) ||
		(j.Expired && (j.Mode != media.Overwrite || j.Retention != Retain || (j.Phase != RemovingBackup && j.Phase != Clean))) ||
		(j.Phase != Reserved && j.Phase != Uploading && j.Phase != RolledBack && (j.Output.Stable == "" || j.Output.Identity == "")) {
		return ErrInvalid
	}
	if j.Phase == Uploading && !j.OnSMB() {
		return ErrInvalid
	}
	if j.Mode == media.Overwrite && !p.Controlled {
		return ErrUncontrolled
	}
	return j.checkNames()
}
