// Package remote joins authenticated v2 runners to a single monitor. A live
// lease allows creating one private scratch object. It never grants authority
// to publish, choose a destination, or modify the media library.
package remote

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
	"squeezarr/v2/internal/storage"
)

const (
	Path            = "/ws/runner/v2"
	protocol        = 2
	subprotocol     = "squeezarr.runner.v2"
	defaultVersion  = "v2-dev"
	maxSlots        = 16
	maxMessage      = 256 << 10
	writeTimeout    = 5 * time.Second
	heartbeat       = 5 * time.Second
	expiry          = 20 * time.Second
	ackTimeout      = 10 * time.Second
	cleanupTimeout  = 10 * time.Second
	greetingTimeout = 30 * time.Second
	defaultStall    = 10 * time.Minute
)

var (
	ErrUnavailable = errors.New("worker_unavailable")
	ErrProtocol    = errors.New("worker_protocol")
	ErrStorage     = errors.New("worker_storage")
	ErrCapacity    = errors.New("worker_capacity")
	ErrSource      = errors.New("worker_source_changed")
	ErrStalled     = errors.New("worker_stalled")
	ErrCleanup     = errors.New("worker_cleanup")
	ErrConfig      = errors.New("worker_configuration")
)

type PoolConfig struct {
	Token   string
	Version string
	// Relay receives encoded bytes into private monitor scratch at SpoolDir.
	// Otherwise SpoolDir is the parent of read-only worker shares.
	Relay         bool
	SpoolDir      string
	Roots         []config.Root
	AllowInsecure bool
	StallTimeout  time.Duration
	OnRegister    func(Worker) (paused bool, err error)
}

type RunnerConfig struct {
	URL     string
	ID      string
	Name    string
	Token   string
	Version string
	// Relay uses local scratch and accepts legacy read-write media mounts.
	// Source descriptors passed to the sandbox are always read-only.
	Relay         bool
	SpoolDir      string
	Roots         []config.Root
	Slots         int
	AllowInsecure bool
	Transport     http.RoundTripper
	Engine        engine.Engine
	// OnReady must return promptly. The initial false invalidates stale health
	// state, and each true is paired with false on disconnect before draining.
	OnReady func(bool)
}

type Worker struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Version      string              `json:"version"`
	Session      string              `json:"session"`
	Roots        []string            `json:"roots"`
	Capabilities engine.Capabilities `json:"capabilities"`
	Slots        int                 `json:"slots"`
	Busy         int                 `json:"busy"`
	Paused       bool                `json:"paused"`
	LastSeen     int64               `json:"lastSeen"`
	Metrics
}

type Job struct {
	ID             string
	Lease          string
	Session        string
	RootID         string
	RelativePath   string
	ExpectedSHA256 string
	Plan           media.Plan
	MaxBytes       int64
}

// Output is an open read-only descriptor on private or shared storage. Copy
// exactly Bytes into a private file and verify SHA256 there before verification.
// Always call Close, including on cancellation, to release the runner slot.
type Output struct {
	File   *os.File
	SHA256 string
	Bytes  int64
	Close  func() error
}

type executor interface {
	Preflight(context.Context) (engine.Capabilities, error)
	Encode(context.Context, *os.File, *os.File, engine.Plan, func(engine.Progress)) error
}

var (
	identifier = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$")
	digest     = regexp.MustCompile("^[a-f0-9]{64}$")
	randomID   = regexp.MustCompile("^[A-Za-z0-9]{26,64}$")
)

func workerID(id string) bool {
	return identifier.MatchString(id) && !strings.EqualFold(id, "local")
}

func label(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= 128 && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

func validateConfig(token, version, spool string, roots []config.Root) error {
	if !label(version) || token == "" || len(token) > 4096 || strings.IndexFunc(token, func(c rune) bool { return c < 33 || c > 126 }) >= 0 {
		return ErrConfig
	}
	if !filepath.IsAbs(spool) || spool == "/" || filepath.Clean(spool) != spool || config.ValidateRoots(roots, spool) != nil {
		return ErrConfig
	}
	return nil
}

func validSource(path string) bool {
	return path != "." && len(path) <= 4096 && utf8.ValidString(path) && !strings.Contains(path, "\\") &&
		strings.IndexFunc(path, unicode.IsControl) < 0 && filepath.IsLocal(path) && filepath.Clean(path) == path && !storage.Reserved(path)
}

// Require every selected encoder, including non-primary audio and video tracks.
// A copy-only plan does not depend on an encoder.
func supports(caps engine.Capabilities, args []string) bool {
	for _, encoder := range media.RequiredEncoders(args) {
		if !slices.Contains(caps.Encoders, encoder) {
			return false
		}
	}
	return true
}
