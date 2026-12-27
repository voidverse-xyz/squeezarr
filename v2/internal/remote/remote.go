// Package remote joins authenticated v2 runners to a single monitor. A live
// lease permits private encoding and, on a home LAN, exclusive creation of
// one monitor-assigned stage. Only the monitor can publish a result.
package remote

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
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
	protocol        = 3
	subprotocol     = "squeezarr.runner.v3"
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
	Token         string
	Version       string
	HomeLAN       bool
	SpoolDir      string
	Roots         []config.Root
	AllowInsecure bool
	StallTimeout  time.Duration
	OnRegister    func(Worker) (paused bool, err error)
}

type RunnerConfig struct {
	URL           string
	ID            string
	Name          string
	Token         string
	Version       string
	HomeLAN       bool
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
	Sessions     map[string]int      `json:"sessions"`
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
	OnTransfer     func()
	ID             string
	Lease          string
	Session        string
	RootID         string
	RelativePath   string
	ExpectedSHA256 string
	Plan           media.Plan
	MaxBytes       int64
}

// Home LAN returns metadata for the monitor's assigned stage. Shared-spool
// and local encodes provide a read-only descriptor. Always acknowledge Close.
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

// Validate each assignment independently on the monitor and the runner.
// Count reservations through cleanup, including concurrent offers.
func supports(caps engine.Capabilities, args []string, device string, busy int) bool {
	if !media.Supports(args, device, caps.Encoders, caps.Software, caps.Devices) {
		return false
	}
	if device == "" {
		return true
	}
	for _, d := range caps.Devices {
		if d.ID == device {
			return busy < d.Limit
		}
	}
	return false
}
