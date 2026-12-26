package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/storage"
)

// Plain worker traffic is a deliberate LAN option. Check the actual TCP peer,
// ignoring forwarded headers. The worker never sends its bearer token via an
// environment proxy or a connection to a public IP, including after DNS changes.
func privatePeer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if r.TLS == nil && (err != nil || !config.LANAddress(peer.Addr())) {
			http.Error(w, "private network required", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func lanTransport() *http.Transport {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	return &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if !config.LANAddress(ip) {
					continue
				}
				// Dial the filtered literal. Never resolve the name a second time.
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
				if err == nil {
					return conn, nil
				}
			}
			return nil, errors.New("cannot reach a private monitor address")
		},
	}
}

// A single bind and the common split movie/TV layout need no per-worker
// configuration. The operator enrolls each physical root once. The catalog
// pins its marker and the protocol verifies that both peers see it.
func discoverRoots(dir string) ([]config.Root, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return nil, errors.New("invalid library location")
	}
	marker, err := storage.ReadMarker(dir)
	if err == nil {
		return []config.Root{{ID: "media", Name: "Media", Group: "media", Path: dir, VirtualPath: "/data", Marker: marker}}, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("cannot read library enrollment")
	}
	roots := []config.Root{
		{ID: "movies", Name: "Movies", Group: "library", VirtualPath: "/data/movies"},
		{ID: "tv", Name: "TV", Group: "library", VirtualPath: "/data/tv"},
	}
	for i := range roots {
		root := &roots[i]
		root.Path = filepath.Join(dir, root.ID)
		root.Marker, err = storage.ReadMarker(root.Path)
		if err != nil {
			return nil, errors.New("library unavailable or not enrolled: check the media mounts and enroll each library once")
		}
	}
	return roots, config.ValidateRoots(roots)
}

func configureRoots(c *config.Config) error {
	if !c.HomeLAN || len(c.Roots) != 1 || c.Roots[0].Marker != "" || os.Getenv("SQUEEZARR_ROOTS") != "" {
		return nil
	}
	roots, err := discoverRoots(c.Roots[0].Path)
	if err != nil {
		return err
	}
	if err := config.ValidateRoots(roots, c.Directory, c.Frontend, c.SpoolDir, c.ScratchDir); err != nil {
		return err
	}
	c.Roots = roots
	return nil
}

// Only the explicit enroll command may create marker files. Normal startup,
// scans, mappings and automatic recovery cannot populate a bare mount point.
func enrollment(args []string) error {
	switch args[0] {
	case "enroll":
		if len(args) < 2 {
			return errors.New("usage: squeezarr enroll ROOT [ROOT ...]")
		}
		for _, dir := range args[1:] {
			if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
				return errors.New("specify absolute library directories")
			}
		}
		for i, dir := range args[1:] {
			if _, err := storage.ReadMarker(dir); err == nil {
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("root %d has an invalid or unreadable marker", i+1)
			}
			if _, err := storage.Enroll(dir); err != nil {
				return fmt.Errorf("cannot enroll root %d, check mount and permissions", i+1)
			}
		}
		return nil
	case "mappings":
		if len(args) > 2 {
			return errors.New("usage: squeezarr mappings [ROOT]")
		}
		dir := "/data"
		if len(args) == 2 {
			dir = args[1]
		}
		roots, err := discoverRoots(dir)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(roots)
	}
	return errors.New("unknown enrollment command")
}
