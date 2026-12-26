package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

var hostLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_-]{0,61}[a-zA-Z0-9])?$`)

// HOST_IP selects the LAN runner, as in v1. Explicit v2 URLs retain the
// original shared-spool mode unless the operator selects home mode.
func (c *Config) configureLAN(env func(string, string) string) error {
	host := env("HOST_IP", "")
	switch env("SQUEEZARR_HOME_LAN", "") {
	case "true":
		c.HomeLAN = true
	case "false":
		if host != "" {
			return errors.New("HOST_IP requires home LAN mode")
		}
	case "":
		c.HomeLAN = host != ""
	default:
		return errors.New("invalid SQUEEZARR_HOME_LAN")
	}
	if !c.HomeLAN {
		return nil
	}

	if host != "" {
		if c.RunnerURL != "" || c.TLSCert != "" {
			return errors.New("choose HOST_IP or a secure runner URL, not both")
		}
		port, err := strconv.Atoi(env("MONITOR_PORT", "3000"))
		if err != nil || port < 1 || port > 65535 {
			return errors.New("invalid MONITOR_PORT")
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if !LANAddress(addr) {
				return errors.New("HOST_IP requires a private address")
			}
		} else {
			if len(host) > 253 {
				return errors.New("invalid HOST_IP")
			}
			for _, label := range strings.Split(host, ".") {
				if !hostLabel.MatchString(label) {
					return errors.New("invalid HOST_IP")
				}
			}
		}
		c.RunnerURL = "ws://" + net.JoinHostPort(host, strconv.Itoa(port)) + "/ws/runner/v2"
	}

	// Never downgrade a TLS server. The listener and dialer additionally
	// check the peer address on every plaintext connection.
	c.AllowInsecure = c.TLSCert == "" && !strings.HasPrefix(c.RunnerURL, "wss://")
	if c.RunnerURL != "" && c.WorkerID == "" {
		c.WorkerID = c.NodeName
		if !identifier.MatchString(c.WorkerID) || strings.EqualFold(c.WorkerID, "local") {
			// Preserve a friendly display name without using it as a path.
			digest := sha256.Sum256([]byte(c.NodeName))
			c.WorkerID = fmt.Sprintf("worker-%x", digest[:10])
		}
	}
	return nil
}

func LANAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsValid() && addr.Zone() == "" && (addr.IsPrivate() || addr.IsLoopback())
}
