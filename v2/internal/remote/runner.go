package remote

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"
)

// Run serves a worker-only process until cancellation or a configuration
// failure. A reconnect never resumes jobs from an earlier session.
func Run(ctx context.Context, cfg RunnerConfig) error {
	return run(ctx, cfg, cfg.Engine, readOnly)
}

func run(ctx context.Context, cfg RunnerConfig, tools executor, isReadOnly func(*os.File) bool) error {
	if cfg.OnReady != nil {
		cfg.OnReady(false)
	}
	cfg.Roots = slices.Clone(cfg.Roots)
	if cfg.Version == "" {
		cfg.Version = defaultVersion
	}
	if cfg.Name == "" {
		cfg.Name = cfg.ID
	}
	if cfg.Slots == 0 {
		cfg.Slots = 1
	}
	if err := validateConfig(cfg.Token, cfg.Version, cfg.SpoolDir, cfg.Roots); err != nil ||
		!workerID(cfg.ID) || !label(cfg.Name) || cfg.Slots < 1 || cfg.Slots > maxSlots || !validURL(cfg.URL, cfg.AllowInsecure) {
		return ErrConfig
	}
	if cfg.Relay {
		// Older runner deployments may have writable source mounts. Only the
		// authenticated relay flow accepts them; FFmpeg always gets O_RDONLY.
		isReadOnly = nil
	}
	delay := time.Second
	for ctx.Err() == nil {
		caps, err := tools.Preflight(ctx)
		if err != nil {
			return err
		}
		h := hello{ID: cfg.ID, Name: cfg.Name, Version: cfg.Version, Slots: cfg.Slots, Capabilities: caps, Relay: cfg.Relay}
		for _, root := range cfg.Roots {
			if _, err := markerProof(root, rand.Text(), isReadOnly); err == nil {
				h.Roots = append(h.Roots, root.ID)
			}
		}
		if len(h.Roots) > 0 {
			if !h.valid(cfg.Version) {
				return ErrConfig
			}
			started := time.Now()
			s := &runner{cfg: cfg, tools: tools, isReadOnly: isReadOnly, hello: h, transport: cfg.Transport}
			err = s.connect(ctx)
			if errors.Is(err, ErrConfig) || errors.Is(err, ErrCleanup) {
				return err
			}
			if time.Since(started) > expiry {
				delay = time.Second
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay = min(delay*2, 30*time.Second)
	}
	return ctx.Err()
}

func validURL(raw string, allowInsecure bool) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery &&
		u.Fragment == "" && u.Path == Path && u.RawPath == "" && (u.Scheme == "wss" || (allowInsecure && u.Scheme == "ws"))
}

type runner struct {
	link
	cfg        RunnerConfig
	tools      executor
	transport  http.RoundTripper
	isReadOnly func(*os.File) bool
	hello      hello
	roots      []string
	spool      *os.File
	meter      meter
}

func (s *runner) connect(ctx context.Context) error {
	dir, err := directory(s.cfg.SpoolDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	s.spool = dir
	if s.cfg.Relay && !privateDirectory(dir) {
		return ErrStorage
	}
	// The open directory pins both the mount and this worker's exclusive
	// use of it. Duplicated job descriptors share the same lock.
	if readOnly(dir) || unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return ErrStorage
	}
	greeting, stop := context.WithTimeout(ctx, greetingTimeout)
	defer stop()
	// Never let redirects relay a bearer credential to a different endpoint.
	client := &http.Client{
		Transport:     s.transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	conn, resp, err := websocket.Dial(greeting, s.cfg.URL, &websocket.DialOptions{
		HTTPClient: client, HTTPHeader: http.Header{"Authorization": []string{"Bearer " + s.cfg.Token}}, Subprotocols: []string{subprotocol},
	})
	if err != nil {
		if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return ErrConfig
		}
		return ErrUnavailable
	}
	defer conn.CloseNow()
	if conn.Subprotocol() != subprotocol {
		return ErrProtocol
	}
	conn.SetReadLimit(maxMessage)
	s.conn = conn
	if err := s.prove(greeting); err != nil {
		return err
	}
	stop()
	return s.work(ctx)
}

func (s *runner) prove(ctx context.Context) error {
	if err := s.send(ctx, "hello", s.hello); err != nil {
		return err
	}
	msg, err := s.read(ctx)
	if err != nil || msg.Type != "challenge" || !randomID.MatchString(msg.Session) {
		return ErrProtocol
	}
	s.session = msg.Session
	request, err := decode[challenge](msg.Body)
	if err != nil || request.Relay != s.cfg.Relay || !randomID.MatchString(request.Nonce) || len(request.Roots) == 0 || len(request.Roots) > len(s.hello.Roots) {
		return ErrProtocol
	}
	response := proof{Markers: make(map[string]string)}
	for _, id := range request.Roots {
		root, ok := rootByID(s.cfg.Roots, id)
		if !ok || !slices.Contains(s.hello.Roots, id) || response.Markers[id] != "" {
			return ErrProtocol
		}
		value, err := markerProof(root, request.Nonce, s.isReadOnly)
		if err != nil {
			return err
		}
		response.Markers[id] = value
	}

	test, err := createScratch(s.spool, request.Nonce)
	if err != nil {
		return err
	}
	s.meter.recovery, err = s.mark(test, owner{ID: request.Nonce, Lease: s.session, Scratch: request.Nonce})
	if err != nil {
		return errors.Join(err, test.remove())
	}
	if err := s.proveSpool(ctx, test, response); err != nil {
		return errors.Join(err, test.remove())
	}
	if err := test.remove(); err != nil {
		return err
	}
	if err := s.recoverSpool(ctx); err != nil {
		return err
	}
	s.roots = request.Roots
	sample, err := s.meter.sample(s.spool)
	if err != nil {
		return err
	}
	if err := s.send(ctx, "ready", sample); err != nil {
		return err
	}
	_, err = expect[struct{}](ctx, s.link, "admitted")
	return err
}

func (s *runner) proveSpool(ctx context.Context, test *scratch, response proof) error {
	var nonce [32]byte
	rand.Read(nonce[:])
	if _, err := test.writer.Write(nonce[:]); err != nil || test.seal() != nil {
		return ErrStorage
	}
	response.SpoolHash = hashBytes(nonce[:])
	if s.cfg.Relay {
		// No shared mount in this mode. Prove local scratch can be sealed
		// and read back, then relay the probe bytes for a monitor-side test.
		response.RelayTest = make([]byte, len(nonce))
		if _, err := io.ReadFull(test.reader, response.RelayTest); err != nil {
			return ErrStorage
		}
	}
	if err := s.send(ctx, "proof", response); err != nil {
		return err
	}
	confirmed, err := expect[[32]byte](ctx, s.link, "confirm")
	if err != nil || confirmed != nonce {
		return ErrStorage
	}
	return nil
}
