// Package config owns operator settings. Browser input cannot select paths or binaries.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type Root struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	Group       string `json:"group"`
	Marker      string `json:"marker"`
	VirtualPath string `json:"virtualPath"`
}

type Config struct {
	Address       string
	Directory     string
	Frontend      string
	Roots         []Root
	Password      string
	Passwordless  bool
	RunnerToken   string
	NodeName      string
	FFmpeg        string
	FFprobe       string
	Publication   string
	RetentionDays int
	LocalSlots    int
	RemoteSlots   int
	RunnerURL     string
	WorkerID      string
	AllowInsecure bool
	SpoolDir      string
	ScratchDir    string
	TLSCert       string
	TLSKey        string
}

const (
	Disabled   = "disabled"
	Adjacent   = "adjacent"
	Controlled = "controlled"
)

func Load() (Config, error) { return read(os.Getenv) }

func read(get func(string) string) (Config, error) {
	env := func(key, fallback string) string {
		value := strings.TrimSpace(get(key))
		if value == "" {
			return fallback
		}
		return value
	}
	port, err := strconv.Atoi(env("PORT", "3000"))
	if err != nil || port < 1 || port > 65535 {
		return Config{}, errors.New("invalid PORT")
	}
	hostname, _ := os.Hostname()
	c := Config{
		Address:       net.JoinHostPort("", strconv.Itoa(port)),
		Directory:     env("CONFIG_DIR", "/config"),
		Frontend:      env("FRONTEND_DIR", "/app/web"),
		Password:      env("SQUEEZARR_PASSWORD", ""),
		RunnerToken:   env("SQUEEZARR_RUNNER_TOKEN", ""),
		NodeName:      env("NODE_NAME", hostname),
		FFmpeg:        env("FFMPEG_PATH", "/usr/bin/ffmpeg"),
		FFprobe:       env("FFPROBE_PATH", "/usr/bin/ffprobe"),
		RunnerURL:     env("SQUEEZARR_RUNNER_URL", ""),
		WorkerID:      env("SQUEEZARR_WORKER_ID", ""),
		Publication:   env("SQUEEZARR_PUBLICATION", Disabled),
		AllowInsecure: env("SQUEEZARR_INSECURE_WORKERS", "") == "true",
		ScratchDir:    env("SQUEEZARR_SCRATCH_DIR", "/scratch"),
		TLSCert:       env("SQUEEZARR_TLS_CERT", ""),
		TLSKey:        env("SQUEEZARR_TLS_KEY", ""),
	}
	if (c.TLSKey == "") != (c.TLSCert == "") {
		return Config{}, errors.New("TLS certificate and key must be configured together")
	}
	if c.TLSKey != "" && (!filepath.IsAbs(c.TLSKey) || !filepath.IsAbs(c.TLSCert)) {
		return Config{}, errors.New("absolute TLS paths required")
	}
	if c.RunnerURL == "" && env("HOST_IP", "") != "" {
		return Config{}, errors.New("set SQUEEZARR_RUNNER_URL for worker mode")
	}
	c.SpoolDir = env("SQUEEZARR_SPOOL_DIR", "/spools")
	if c.RunnerURL != "" {
		c.SpoolDir = env("SQUEEZARR_SPOOL_DIR", "/spool")
		if c.WorkerID == "" || c.Publication != Disabled {
			return Config{}, errors.New("worker requires a stable ID and cannot publish")
		}
	}
	if c.Publication != Disabled && c.Publication != Adjacent && c.Publication != Controlled {
		return Config{}, errors.New("invalid publication mode")
	}
	c.LocalSlots, err = strconv.Atoi(env("SQUEEZARR_LOCAL_SLOTS", "1"))
	if err != nil || c.LocalSlots < 0 || c.LocalSlots > 16 {
		return Config{}, errors.New("local slots must be between 0 and 16")
	}
	c.RemoteSlots, err = strconv.Atoi(env("SQUEEZARR_WORKER_SLOTS", "1"))
	if err != nil || c.RemoteSlots < 1 || c.RemoteSlots > 16 {
		return Config{}, errors.New("worker slots must be between 1 and 16")
	}
	c.RetentionDays, err = strconv.Atoi(env("SQUEEZARR_RETENTION_DAYS", "0"))
	if err != nil || c.RetentionDays < 0 || c.RetentionDays > 3650 {
		return Config{}, errors.New("retention must be between 0 and 3650 days")
	}
	c.Passwordless = c.Password == "" && env("SQUEEZARR_PASSWORDLESS", "") == "true"
	if c.RunnerURL == "" && !c.Passwordless && c.Password == "" {
		return Config{}, errors.New("set an admin password or explicitly enable passwordless mode")
	}
	if c.RunnerToken == "" || c.RunnerToken == c.Password {
		return Config{}, errors.New("set a distinct runner token")
	}
	if !filepath.IsAbs(c.Directory) || !filepath.IsAbs(c.Frontend) || !filepath.IsAbs(c.FFmpeg) || !filepath.IsAbs(c.FFprobe) {
		return Config{}, errors.New("absolute configuration and executable paths required")
	}
	c.Directory = filepath.Clean(c.Directory)
	raw := env("SQUEEZARR_ROOTS", "")
	if raw == "" {
		c.Roots = []Root{{ID: "media", Name: "Media", Path: env("DATA_DIR", "/data"), VirtualPath: "/data", Marker: env("SQUEEZARR_ROOT_MARKER", "")}}
	} else {
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if !json.Valid([]byte(raw)) || dec.Decode(&c.Roots) != nil {
			return Config{}, errors.New("invalid SQUEEZARR_ROOTS configuration")
		}
	}
	private := []string{c.Directory, c.Frontend, c.SpoolDir, c.ScratchDir}
	for i, p := range private {
		if !filepath.IsAbs(p) || p == "/" || filepath.Clean(p) != p {
			return Config{}, errors.New("invalid application directory")
		}
		for _, other := range private[:i] {
			if overlaps(p, other) {
				return Config{}, errors.New("application directories overlap")
			}
		}
	}
	if err := ValidateRoots(c.Roots, private...); err != nil {
		return Config{}, err
	}
	return c, nil
}

var identifier = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$")

func ValidateRoots(roots []Root, private ...string) error {
	if len(roots) == 0 || len(roots) > 64 {
		return errors.New("configure between one and 64 media roots")
	}
	seen := map[string]bool{}
	for i := range roots {
		root := &roots[i]
		if root.Name == "" {
			root.Name = root.ID
		}
		if root.Group == "" {
			root.Group = root.ID
		}
		if root.VirtualPath == "" {
			root.VirtualPath = filepath.Join("/data", root.ID)
		}
		root.Path = filepath.Clean(root.Path)
		if !identifier.MatchString(root.ID) || !identifier.MatchString(root.Group) || seen[root.ID] {
			return errors.New("invalid or duplicate media root ID or group")
		}
		if !filepath.IsAbs(root.Path) || root.Path == "/" || !filepath.IsAbs(root.VirtualPath) || root.VirtualPath != filepath.Clean(root.VirtualPath) {
			return fmt.Errorf("invalid location for root %s", root.ID)
		}
		if len(root.Marker) > 128 || strings.ContainsAny(root.Marker, "\r\n\x00") {
			return errors.New("invalid root enrollment marker")
		}
		for _, dir := range private {
			if overlaps(dir, root.Path) {
				return errors.New("media and application directories overlap")
			}
		}
		for _, other := range roots[:i] {
			if overlaps(other.Path, root.Path) || overlaps(other.VirtualPath, root.VirtualPath) || (root.Marker != "" && root.Marker == other.Marker) {
				return errors.New("media roots require unique, nonoverlapping paths and markers")
			}
		}
		seen[root.ID] = true
	}
	return nil
}

func overlaps(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	return a == b || a == "/" || b == "/" || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
