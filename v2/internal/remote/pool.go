package remote

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"io"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
)

// Pool owns live reservations only. The scheduler is responsible for durable
// attempts, retry policy and the final check of publication authority.
type Pool struct {
	cfg        PoolConfig
	ctx        context.Context
	cancel     context.CancelFunc
	isReadOnly func(*os.File) bool
	mu         sync.Mutex
	peers      map[string]*peer
}

type peer struct {
	link
	ctx    context.Context
	cancel context.CancelFunc

	// Pool.mu protects these fields and the assignment state. No socket or
	// filesystem I/O is performed while holding it.
	worker       Worker
	ready        bool
	lastBeat     time.Time
	sequence     int64
	pendingPause *bool
	jobs         map[string]*assignment
}

func NewPool(cfg PoolConfig) (*Pool, error) {
	cfg.Roots = slices.Clone(cfg.Roots)
	if cfg.Version == "" {
		cfg.Version = defaultVersion
	}
	if cfg.StallTimeout == 0 {
		cfg.StallTimeout = defaultStall
	}
	if err := validateConfig(cfg.Token, cfg.Version, cfg.SpoolDir, cfg.Roots); err != nil || cfg.StallTimeout <= 0 {
		return nil, ErrConfig
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Pool{cfg: cfg, ctx: ctx, cancel: cancel, isReadOnly: readOnly, peers: make(map[string]*peer)}, nil
}

func (p *Pool) Close() error {
	p.cancel()
	return nil
}

func (p *Pool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != Path || r.URL.RawQuery != "" || r.Header.Get("Origin") != "" {
		http.Error(w, "invalid worker endpoint", http.StatusBadRequest)
		return
	}
	if r.TLS == nil && !p.cfg.AllowInsecure {
		http.Error(w, "TLS required", http.StatusForbidden)
		return
	}
	if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+p.cfg.Token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if p.ctx.Err() != nil {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{subprotocol}})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	if conn.Subprotocol() != subprotocol {
		return
	}
	conn.SetReadLimit(maxMessage)

	ctx, cancel := context.WithCancel(p.ctx)
	defer cancel()
	s := &peer{link: link{conn: conn}, ctx: ctx, cancel: cancel, jobs: make(map[string]*assignment)}
	greeting, stop := context.WithTimeout(ctx, greetingTimeout)
	defer stop()
	h, err := expect[hello](greeting, s.link, "hello")
	if err != nil || h.HomeLAN != p.cfg.HomeLAN || !h.valid(p.cfg.Version) || !p.register(s, h) {
		return
	}
	defer p.unregister(s)
	if err := p.admit(greeting, s, h.Roots); err != nil {
		return
	}
	stop()
	p.receive(s)
}

func (p *Pool) register(s *peer, h hello) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.peers[h.ID]; exists || p.ctx.Err() != nil || len(p.peers) >= 256 {
		return false
	}
	s.worker = Worker{ID: h.ID, Name: h.Name, Version: h.Version, Slots: h.Slots, Capabilities: h.Capabilities}
	p.peers[h.ID] = s
	return true
}

func (p *Pool) unregister(s *peer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s.cancel()
	if p.peers[s.worker.ID] == s {
		delete(p.peers, s.worker.ID)
	}
}

func (p *Pool) admit(ctx context.Context, s *peer, advertised []string) error {
	request := challenge{Nonce: rand.Text(), HomeLAN: p.cfg.HomeLAN}
	expected := make(map[string]string)
	for _, root := range p.cfg.Roots {
		if !slices.Contains(advertised, root.ID) {
			continue
		}
		hash, err := markerProof(root, request.Nonce, nil)
		if err != nil {
			continue
		}
		request.Roots = append(request.Roots, root.ID)
		expected[root.ID] = hash
	}
	if len(request.Roots) == 0 {
		return ErrStorage
	}
	s.session = rand.Text()
	if err := s.send(ctx, "challenge", request); err != nil {
		return err
	}
	response, err := expect[proof](ctx, s.link, "proof")
	if err != nil || len(response.Markers) != len(expected) {
		return ErrProtocol
	}
	for id, value := range expected {
		if response.Markers[id] != value {
			return ErrStorage
		}
	}
	if request.HomeLAN {
		if response.SpoolHash != "" {
			return ErrProtocol
		}
		if err := s.send(ctx, "confirm", struct{}{}); err != nil {
			return err
		}
	} else {
		// Prove reciprocal visibility of this worker's shared spool.
		var nonce [32]byte
		f, openErr := p.openOutput(s.worker.ID, request.Nonce, int64(len(nonce)))
		if openErr != nil {
			return openErr
		}
		_, err = io.ReadFull(f, nonce[:])
		f.Close()
		if err != nil || hashBytes(nonce[:]) != response.SpoolHash {
			return ErrStorage
		}
		if err := s.send(ctx, "confirm", nonce); err != nil {
			return err
		}
	}
	sample, err := expect[Metrics](ctx, s.link, "ready")
	if err != nil || !sample.valid() || !sample.validTelemetry(s.worker.Capabilities.Devices) || sample.AvailableBytes <= 0 {
		return ErrStorage
	}

	// Initial registration may consult persistent pause state. Keep that
	// operation outside the lock and do not expose provisional slots.
	w := s.worker
	w.Session = s.session
	w.Roots = request.Roots
	w.update(sample, time.Now())
	if p.cfg.OnRegister != nil {
		w.Paused, err = p.cfg.OnRegister(w.clone())
		if err != nil {
			return ErrUnavailable
		}
	}
	if err := s.send(ctx, "admitted", struct{}{}); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	if s.pendingPause != nil {
		w.Paused = *s.pendingPause
		s.pendingPause = nil
	}
	s.worker = w
	s.lastBeat = time.Now()
	s.ready = true
	return nil
}

func (w Worker) clone() Worker {
	w.Roots = slices.Clone(w.Roots)
	w.Capabilities.Encoders = slices.Clone(w.Capabilities.Encoders)
	w.Capabilities.Software = slices.Clone(w.Capabilities.Software)
	w.Capabilities.Devices = slices.Clone(w.Capabilities.Devices)
	for i, d := range w.Capabilities.Devices {
		w.Capabilities.Devices[i].Formats = slices.Clone(d.Formats)
		w.Capabilities.Devices[i].Errors = slices.Clone(d.Errors)
	}
	w.Metrics = w.Metrics.clone()
	return w
}

func (w *Worker) update(m Metrics, now time.Time) {
	w.LastSeen = now.UnixMilli()
	// Use the monitor's clock for session timestamps, independent of skew
	// between hosts and the worker's own reported process uptime.
	m.ConnectedAt = w.ConnectedAt
	if m.ConnectedAt == 0 {
		m.ConnectedAt = w.LastSeen
	}
	w.Metrics = m
}

func (p *Pool) Workers() []Worker { return p.snapshot("", nil) }

func (p *Pool) Eligible(rootID string, plan media.Plan) []Worker {
	if !identifier.MatchString(rootID) || media.ValidateArgs(plan.Args) != nil {
		return []Worker{}
	}
	return p.snapshot(rootID, &plan)
}

func (p *Pool) snapshot(rootID string, plan *media.Plan) []Worker {
	p.mu.Lock()
	defer p.mu.Unlock()
	workers := make([]Worker, 0, len(p.peers))
	for _, s := range p.peers {
		if !s.live() || (plan != nil && !s.eligible(rootID, *plan)) {
			continue
		}
		w := s.worker.clone()
		w.Sessions = make(map[string]int, len(w.Capabilities.Devices))
		for _, d := range w.Capabilities.Devices {
			w.Sessions[d.ID] = 0
		}
		for _, job := range s.jobs {
			if job.device != "" && job.encoding && !job.completed {
				w.Sessions[job.device]++
			}
		}
		workers = append(workers, w)
	}
	slices.SortFunc(workers, func(a, b Worker) int { return cmp.Compare(a.ID, b.ID) })
	return workers
}

func (s *peer) live() bool {
	return s != nil && s.ready && s.ctx.Err() == nil && time.Since(s.lastBeat) < expiry
}

func (s *peer) eligible(rootID string, plan media.Plan) bool {
	w := s.worker
	busy := 0
	for _, job := range s.jobs {
		if job.device == plan.DeviceID {
			busy++
		}
	}
	return !w.Paused && w.Busy < w.Slots && w.AvailableBytes > 0 && slices.Contains(w.Roots, rootID) && supports(w.Capabilities, plan.Args, plan.DeviceID, busy)
}

func (p *Pool) Pause(workerID string, paused bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.peers[workerID]
	// A persistent pause can arrive while OnRegister loads the previous
	// desired state. Honor the newer instruction before exposing the slot.
	if s != nil && !s.ready && s.ctx.Err() == nil {
		s.pendingPause = &paused
		return nil
	}
	if !s.live() {
		return ErrUnavailable
	}
	s.worker.Paused = paused
	return nil
}

func rootByID(roots []config.Root, id string) (config.Root, bool) {
	for _, root := range roots {
		if root.ID == id {
			return root, true
		}
	}
	return config.Root{}, false
}
