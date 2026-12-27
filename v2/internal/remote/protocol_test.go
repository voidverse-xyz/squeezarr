package remote

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"squeezarr/v2/internal/engine"
	"squeezarr/v2/internal/media"
)

func TestTransportConfiguration(t *testing.T) {
	l := newLab(t, nil)
	for _, raw := range []string{"http://monitor" + Path, "ws://monitor" + Path, "wss://monitor/ws/runner", "wss://monitor" + Path + "?key=test", "wss://user@monitor" + Path, "wss://monitor" + Path + "#fragment"} {
		if validURL(raw, false) {
			t.Errorf("unsafe URL accepted: %q", raw)
		}
	}
	if !validURL("wss://monitor"+Path, false) || !validURL("ws://monitor"+Path, true) {
		t.Fatal("supported transport rejected")
	}
	for _, modify := range []func(*RunnerConfig){
		func(c *RunnerConfig) { c.ID = "local" }, func(c *RunnerConfig) { c.ID = "../worker" },
		func(c *RunnerConfig) { c.Slots = maxSlots + 1 }, func(c *RunnerConfig) { c.Token = "" },
		func(c *RunnerConfig) { c.SpoolDir = c.Roots[0].Path }, func(c *RunnerConfig) { c.AllowInsecure = false },
	} {
		cfg := l.cfg
		modify(&cfg)
		if err := Run(t.Context(), cfg); !errors.Is(err, ErrConfig) {
			t.Errorf("invalid runner config got %v", err)
		}
	}
	cfg := l.pool.cfg
	cfg.Roots = nil
	if _, err := NewPool(cfg); !errors.Is(err, ErrConfig) {
		t.Error("empty roots accepted")
	}
}

func TestIndependentWorkerAuthentication(t *testing.T) {
	l := newLab(t, nil)
	for _, tc := range []struct {
		path   string
		auth   string
		origin string
		status int
	}{
		{Path, "", "", 401}, {Path, "Bearer " + rand.Text(), "", 401},
		{Path, "Bearer " + l.cfg.Token, "https://example.invalid", 400},
		{Path + "?token=unused", "Bearer " + l.cfg.Token, "", 400},
		{"/ws/runner", "Bearer " + l.cfg.Token, "", 400},
	} {
		req := httptest.NewRequest("GET", tc.path, nil)
		req.Header.Set("Authorization", tc.auth)
		req.Header.Set("Origin", tc.origin)
		resp := httptest.NewRecorder()
		l.pool.ServeHTTP(resp, req)
		if resp.Code != tc.status || strings.Contains(resp.Body.String(), l.cfg.Token) {
			t.Errorf("endpoint %q returned %d", tc.path, resp.Code)
		}
	}
	secure := newLab(t, func(cfg *PoolConfig) { cfg.AllowInsecure = false })
	req := httptest.NewRequest("GET", Path, nil)
	req.Header.Set("Authorization", "Bearer "+secure.cfg.Token)
	resp := httptest.NewRecorder()
	secure.pool.ServeHTTP(resp, req)
	if resp.Code != 403 {
		t.Error("unencrypted worker admitted without opt-in")
	}

	wrong := l.cfg
	wrong.Token = rand.Text()
	if err := run(t.Context(), wrong, fakeTools{}, mountedRO); !errors.Is(err, ErrConfig) {
		t.Errorf("wrong credential: %v", err)
	}
	if len(l.pool.Workers()) != 0 {
		t.Fatal("failed enrollment advertised worker")
	}
}

func TestCredentialRedirectProhibited(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed redirect from worker endpoint")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+Path, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	l := newLab(t, nil)
	r := &runner{cfg: l.cfg}
	r.cfg.URL = "ws" + strings.TrimPrefix(source.URL, "http") + Path
	if err := r.connect(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("redirect: %v", err)
	}
}

func (l *lab) instance(t *testing.T) *runner {
	t.Helper()
	cap, err := (fakeTools{}).Preflight(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return &runner{cfg: l.cfg, mountAllowed: mountedRO, tools: fakeTools{}, hello: hello{
		ID: l.cfg.ID, Name: l.cfg.Name, Version: defaultVersion, Slots: l.cfg.Slots, Capabilities: cap, Roots: []string{"films"},
	}}
}

func TestEnrollmentRejectsWrongMountVersionAndCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *lab, *runner)
	}{
		{"version", func(t *testing.T, l *lab, r *runner) { r.hello.Version = "earlier" }},
		{"no encoders", func(t *testing.T, l *lab, r *runner) { r.hello.Capabilities.Encoders = nil }},
		{"unknown policy", func(t *testing.T, l *lab, r *runner) { r.hello.Capabilities.HardwareStatus = "" }},
		{"unverified hardware", func(t *testing.T, l *lab, r *runner) {
			r.hello.Capabilities.Encoders = []string{"libx265", "hevc_qsv"}
		}},
		{"only audio", func(t *testing.T, l *lab, r *runner) {
			r.hello.Capabilities.Encoders = []string{"aac"}
		}},
		{"writable source", func(t *testing.T, l *lab, r *runner) { r.mountAllowed = readOnly }},
		{"writable monitor spool", func(t *testing.T, l *lab, r *runner) { l.pool.isReadOnly = readOnly }},
		{"other spool", func(t *testing.T, l *lab, r *runner) { r.cfg.SpoolDir = t.TempDir() }},
		{"other marker", func(t *testing.T, l *lab, r *runner) {
			r.cfg.Roots = slices.Clone(r.cfg.Roots)
			r.cfg.Roots[0].Marker = rand.Text()
			file := filepath.Join(r.cfg.Roots[0].Path, ".squeezarr-root")
			if err := os.Chmod(file, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(r.cfg.Roots[0].Marker), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLab(t, nil)
			r := l.instance(t)
			tc.change(t, l, r)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			if err := r.connect(ctx); err == nil || ctx.Err() != nil {
				t.Fatalf("unqualified runner did not fail promptly: %v", err)
			}
			if len(l.pool.Workers()) != 0 {
				t.Fatal("unqualified worker visible")
			}
			l.checkClean(t)
		})
	}
}

func TestDuplicateWorkerRejected(t *testing.T) {
	l := newLab(t, nil)
	first := l.start(t, fakeTools{})
	r := l.instance(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := r.connect(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("duplicate enrollment not rejected")
	}
	if workers := l.pool.Workers(); len(workers) != 1 || workers[0].Session != first.Session {
		t.Fatal("duplicate evicted original session")
	}
}

func TestVersionedFramesAndStrictBodies(t *testing.T) {
	l := newLab(t, nil)
	for _, tc := range []struct {
		kind    websocket.MessageType
		message string
	}{
		{websocket.MessageBinary, "ignored"},
		{websocket.MessageText, `{"version":1,"session":"","type":"hello","body":{}}`},
		{websocket.MessageText, `{"version":2,"session":"","type":"hello","body":{"executable":"ffmpeg"}}`},
		{websocket.MessageText, strings.Repeat("x", maxMessage+1)},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		conn, _, err := websocket.Dial(ctx, l.cfg.URL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + l.cfg.Token}}, Subprotocols: []string{subprotocol},
		})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		_ = conn.Write(ctx, tc.kind, []byte(tc.message))
		_, _, err = conn.Read(ctx)
		conn.CloseNow()
		if ctx.Err() != nil || err == nil {
			t.Error("invalid frame did not disconnect runner")
		}
		cancel()
	}
	for _, raw := range []string{`{"id":"a","id":"b","lease":"x","scratch":"y"}`, `{"id":"a","lease":"x","scratch":"y","path":"/"}`, `{"ID":"a","lease":"x","scratch":"y"}`, `null`} {
		if _, err := decode[owner]([]byte(raw)); err == nil {
			t.Errorf("accepted ambiguous owner: %s", raw)
		}
	}
}

func TestOfferValidation(t *testing.T) {
	l := newLab(t, nil)
	j := l.job()
	valid := offer{Owner: owner{ID: j.ID, Lease: j.Lease, Scratch: rand.Text()}, RootID: j.RootID, RelativePath: j.RelativePath, ExpectedSHA256: j.ExpectedSHA256,
		Args: j.Plan.Args, Extension: j.Plan.Extension, MaxBytes: j.MaxBytes}
	if err := valid.validate(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".", "", "../input", "folder/../video.mkv", "/absolute", "a//b", "a\\b", "x\x00y", ".squeezarr-root", "sub/.squeezarr-file", "x.transcodeTmp.test"} {
		o := valid
		o.RelativePath = name
		if err := o.validate(); err == nil {
			t.Errorf("accepted path %q", name)
		}
	}
	for _, modify := range []func(*offer){
		func(o *offer) { o.Owner.Scratch = "../secret" }, func(o *offer) { o.ExpectedSHA256 = "" },
		func(o *offer) { o.Extension = "tee" }, func(o *offer) { o.MaxBytes = -1 },
		func(o *offer) { o.Args = []string{"-map", "0", "-c", "copy", "-i", "/outside"} },
	} {
		o := valid
		modify(&o)
		if err := o.validate(); err == nil {
			t.Error("invalid offer accepted")
		}
	}
	if (progress{Stage: "encoding", Sample: engine.Progress{Speed: math.NaN()}}).valid() {
		t.Error("NaN sample accepted")
	}
}

func TestMonitorLeaseStateMachine(t *testing.T) {
	l := newLab(t, nil)
	p := l.pool
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &peer{ctx: ctx, cancel: cancel, ready: true, lastBeat: time.Now(), worker: Worker{ID: "one", Slots: 1}, jobs: map[string]*assignment{}}
	a := &assignment{owner: owner{ID: rand.Text(), Lease: rand.Text(), Scratch: rand.Text()}, limit: 100, deadline: time.Now().Add(ackTimeout),
		result: make(chan result, 1), cleaned: make(chan bool, 1), acknowledged: make(chan struct{})}
	s.jobs[a.owner.Lease] = a
	send := func(kind string, body any) bool {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.accept(s, frame{Type: kind, Body: raw})
		return err == nil
	}
	good := result{Owner: a.owner, Bytes: 5, SHA256: hashBytes([]byte("small"))}
	if send("result", good) || !send("ack", a.owner) || send("ack", a.owner) {
		t.Fatal("invalid acknowledgment ordering")
	}
	pulse := pulse{Sequence: 1, Leases: []string{a.owner.Lease}, Metrics: Resources()}
	if !send("heartbeat", pulse) || send("heartbeat", pulse) {
		t.Fatal("accepted replayed heartbeat")
	}
	stale := good
	stale.Owner.Scratch = rand.Text()
	if send("result", stale) {
		t.Fatal("accepted stale result")
	}
	oversized := good
	oversized.Bytes = a.limit
	if send("result", oversized) {
		t.Fatal("accepted oversized result")
	}
	if !send("result", good) || send("result", good) {
		t.Fatal("accepted duplicate result")
	}
	a.deadline = time.Now().Add(-time.Second)
	pulse.Sequence++
	if send("heartbeat", pulse) {
		t.Fatal("revived expired lease")
	}
}

func TestHardwareFailureHandshake(t *testing.T) {
	h := newLab(t, nil).instance(t).hello
	c := &h.Capabilities
	c.LandlockABI = 5
	c.HardwareStatus = engine.HardwareVerified
	c.Encoders = append(c.Encoders, "hevc_vaapi")
	c.Devices = []media.Device{{ID: "drm-test", Limit: 1, Vendor: "AMD", Formats: []media.Format{{Encoder: "hevc_vaapi", Backend: "vaapi", Profile: "Main", BitDepth: 8, PixelFormat: "yuv420p"}}}}
	const failure = "hevc_vaapi:10:hevc_sps_conflict"
	c.Devices[0].Errors = []string{failure}
	if !h.valid(defaultVersion) {
		t.Fatalf("valid report rejected %+v", h)
	}
	for _, extra := range []string{failure, "hevc_vaapi:10:encoder_timeout", "hevc_vaapi:8:encoder_failed", "hevc_vaapi:12:decoder_failed", "h264_vaapi:10:encoder_failed", "h264_vaapi:8:hevc_sps_invalid", "hevc_qsv:8:encoder_failed", "av1_vaapi:8:private/path", "libx265:10:decoder_failed", "vp9_vaapi:8", "vp9_vaapi:8:encoder_timeout:extra"} {
		c.Devices[0].Errors = []string{failure, extra}
		if h.valid(defaultVersion) {
			t.Fatal("accepted invalid diagnostics", extra)
		}
	}
}
