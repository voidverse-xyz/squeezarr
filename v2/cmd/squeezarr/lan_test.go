package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/storage"
)

func TestLANPeerFilter(t *testing.T) {
	handler := privatePeer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, sample := range []struct {
		address string
		status  int
	}{
		{"127.0.0.1:3010", 204}, {"[fd00::2]:3000", 204}, {"203.0.113.10:1234", 403}, {"[::ffff:203.0.113.4]:3022", 403}, {"bad-input", 403},
	} {
		req := httptest.NewRequest("GET", "/ws/runner/v2", nil)
		req.Header.Set("X-Forwarded-For", "127.0.0.1")
		req.RemoteAddr = sample.address
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != sample.status {
			t.Fatal("unexpected status", recorder.Code)
		}
	}
}

func TestLegacyLANTransport(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.invalid")
	t.Setenv("ALL_PROXY", "http://proxy.invalid")
	tr := lanTransport()
	if tr.Proxy != nil {
		t.Fatal("proxy must never receive runner token")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := tr.DialContext(ctx, "tcp", "203.0.113.1:3002"); err == nil {
		t.Fatal("public address allowed")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := tr.DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestDiscoverEnrolledLibraries(t *testing.T) {
	dir := t.TempDir()
	c := config.Config{HomeLAN: true, Roots: []config.Root{{ID: "media", Path: dir}}}
	t.Setenv("SQUEEZARR_ROOTS", "")
	if err := configureRoots(&c); err == nil {
		t.Fatal("bare directory silently accepted")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("startup wrote to library")
	}
	if err := enrollment([]string{"enroll", dir}); err != nil {
		t.Fatal(err)
	}
	marker, _ := storage.ReadMarker(dir)
	if err := enrollment([]string{"enroll", dir}); err != nil {
		t.Fatal(err)
	}
	if err := configureRoots(&c); err != nil || len(c.Roots) != 1 || c.Roots[0].Marker != marker || marker == "" || c.Roots[0].VirtualPath != "/data" {
		t.Fatal("invalid enrollment", err)
	}
	split := t.TempDir()
	for _, name := range []string{"movies", "tv"} {
		path := filepath.Join(split, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := storage.Enroll(path); err != nil {
			t.Fatal(err)
		}
		if name == "movies" {
			if _, err := discoverRoots(split); err == nil {
				t.Fatal("accepted partially enrolled split layout")
			}
		}
	}
	roots, err := discoverRoots(split)
	if err != nil || len(roots) != 2 || roots[0].ID != "movies" || roots[1].VirtualPath != "/data/tv" || roots[0].Group != roots[1].Group || roots[0].Marker == roots[1].Marker {
		t.Fatal("invalid split layout", err)
	}
}
