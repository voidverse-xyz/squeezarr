package engine

import (
	"bufio"
	"io"
	"os"
	"strings"
)

// Look up PCI names only at preflight. A numeric device ID remains useful
// when the local PCI database is absent or older than the hardware.
func (g gpu) model() string {
	id := g.device.Model
	if !pciID.MatchString(id) || g.uuid != "" {
		return id
	}
	vendor := readAttribute(g.sys + "/vendor")
	if !pciID.MatchString(vendor) {
		return id
	}
	f, err := os.Open("/usr/share/misc/pci.ids")
	if err != nil {
		return id
	}
	defer f.Close()
	if model := pciModel(f, vendor[2:], id[2:]); label(model) {
		return model
	}
	return id
}

func pciModel(r io.Reader, vendor, device string) string {
	s := bufio.NewScanner(r)
	matched := false
	for s.Scan() {
		line := s.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		if line[0] != '\t' {
			if matched {
				break
			}
			matched = strings.HasPrefix(line, vendor+" ")
		} else if matched && strings.HasPrefix(line, "\t"+device+" ") {
			return strings.TrimSpace(line[5:])
		}
	}
	return ""
}
