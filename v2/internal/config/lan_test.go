package config

import (
	"strings"
	"testing"
)

func TestLegacyWorkerSettings(t *testing.T) {
	m := map[string]string{"HOST_IP": "monitor", "SQUEEZARR_RUNNER_TOKEN": "lab", "NODE_NAME": "render-01"}
	load := func() (Config, error) { return read(func(key string) string { return m[key] }) }
	c, err := load()
	if err != nil || !c.HomeLAN || c.RunnerURL != "ws://monitor:3000/ws/runner/v2" || !c.AllowInsecure || c.WorkerID != "render-01" || c.SpoolDir != "/spool" || c.Publication != Disabled || c.Roots[0].Path != "/data" {
		t.Fatal("legacy connection settings", err)
	}
	m["HOST_IP"] = "fd00::2"
	m["MONITOR_PORT"] = "3002"
	m["NODE_NAME"] = "Living Room"
	c, err = load()
	next, _ := load()
	if err != nil || c.RunnerURL != "ws://[fd00::2]:3002/ws/runner/v2" || c.NodeName != "Living Room" || !strings.HasPrefix(c.WorkerID, "worker-") || next.WorkerID != c.WorkerID {
		t.Fatal("friendly name and custom port", err)
	}
	m["SQUEEZARR_WORKER_ID"] = "pinned"
	c, err = load()
	if err != nil || c.WorkerID != "pinned" {
		t.Fatal("explicit worker id lost")
	}
	for _, v := range []string{"-1", "0", "65536", "not-a-port"} {
		m["MONITOR_PORT"] = v
		if _, err := load(); err == nil {
			t.Errorf("accepted invalid port %q", v)
		}
	}
	delete(m, "MONITOR_PORT")
	for _, v := range []string{"ws://example", "host:3002", "x/y", "token@host", "example?token", "0.0.0.0", "203.0.113.1", "::ffff:203.0.113.3", "169.254.169.254", "fe80::1%eth0", "host..invalid"} {
		m["HOST_IP"] = v
		if _, err := load(); err == nil {
			t.Errorf("accepted invalid host %q", v)
		}
	}
	m["HOST_IP"] = "monitor"
	for k, v := range map[string]string{"SQUEEZARR_HOME_LAN": "false", "SQUEEZARR_RUNNER_URL": "wss://example/ws/runner/v2", "SQUEEZARR_PUBLICATION": "controlled", "SQUEEZARR_RUNNER_TOKEN": ""} {
		m[k] = v
		if _, err := load(); err == nil {
			t.Errorf("accepted invalid combination %q", k)
		}
		delete(m, k)
		m["SQUEEZARR_RUNNER_TOKEN"] = "lab"
	}
}

func TestLANDoesNotReplaceSecureDefaults(t *testing.T) {
	m := map[string]string{"SQUEEZARR_RUNNER_TOKEN": "lab", "SQUEEZARR_PASSWORDLESS": "true"}
	load := func() (Config, error) { return read(func(key string) string { return m[key] }) }
	c, err := load()
	if err != nil || c.HomeLAN || c.AllowInsecure {
		t.Fatal("changed default security")
	}
	m["SQUEEZARR_HOME_LAN"] = "true"
	c, err = load()
	if err != nil || !c.HomeLAN || !c.AllowInsecure || c.Publication != Disabled {
		t.Fatal("home mode did not select private LAN")
	}
	m["SQUEEZARR_TLS_CERT"] = "/cert"
	m["SQUEEZARR_TLS_KEY"] = "/key"
	c, err = load()
	if err != nil || c.AllowInsecure {
		t.Fatal("TLS downgrade")
	}
	m["SQUEEZARR_HOME_LAN"] = "yes"
	if _, err := load(); err == nil {
		t.Fatal("accepted unknown LAN mode")
	}
}
