package legacy

import (
	"cmp"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/storage"
)

var rootKey = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func absolute(name string) bool {
	return path.IsAbs(name) && name != "/" && name == path.Clean(name) && utf8.ValidString(name) && !strings.ContainsRune(name, unicode.ReplacementChar) &&
		!strings.Contains(name, "\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

// The historical path prefixes may be nested. Virtual roots still obey the
// same disjointness and enrollment rules as a new monitor installation.
func validateRoots(values []config.Root) ([]config.Root, error) {
	roots := slices.Clone(values)
	if len(roots) == 0 || len(roots) > 64 {
		return nil, ErrMapping
	}
	seen := map[string]bool{}
	for i := range roots {
		r := &roots[i]
		if !absolute(r.Path) || !absolute(r.VirtualPath) || !rootKey.MatchString(r.ID) ||
			r.Marker == "" || strings.TrimSpace(r.Marker) != r.Marker || len(r.Marker) > 128 ||
			strings.ContainsAny(r.Marker, "\r\n\x00") {
			return nil, ErrMapping
		}
		if r.Group == "" {
			r.Group = r.ID
		}
		if !rootKey.MatchString(r.Group) {
			return nil, ErrMapping
		}
		if r.Name == "" {
			r.Name = r.ID
		}
		for _, key := range []string{"id:" + strings.ToLower(r.ID), "path:" + strings.ToLower(r.Path), "marker:" + r.Marker} {
			if seen[key] {
				return nil, ErrMapping
			}
			seen[key] = true
		}
		for _, prior := range roots[:i] {
			a, b := strings.ToLower(prior.VirtualPath), strings.ToLower(r.VirtualPath)
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return nil, ErrMapping
			}
		}
	}
	slices.SortFunc(roots, func(a, b config.Root) int {
		if n := cmp.Compare(len(b.Path), len(a.Path)); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return roots, nil
}

func (a *assessment) resolve(name string) (config.Root, string, bool) {
	if !absolute(name) {
		a.block("unrepresentable_path", name)
		return config.Root{}, "", false
	}
	for _, root := range a.Roots {
		if name == root.Path {
			break
		}
		relative, ok := strings.CutPrefix(name, root.Path+"/")
		if !ok {
			continue
		}
		for _, part := range strings.Split(relative, "/") {
			if len(part) > 255 {
				a.block("unrepresentable_path", name)
				return config.Root{}, "", false
			}
		}
		return root, relative, true
	}
	a.block("outside_root", name)
	return config.Root{}, "", false
}

func (a *assessment) reserveSource(file File) bool {
	if storage.Reserved(file.Path) {
		a.block("reserved_source_path", file.Path)
		return false
	}
	key := strings.ToLower(file.RootID + "/" + file.Path)
	if a.paths[key] != "" || a.exclusions[key] != "" {
		a.block("source_path_collision", file.Path)
		return false
	}
	a.paths[key] = file.ID
	return true
}

// Exclusions are independent of whether an old result can be trusted or
// re-created. A stale scratch name must not become a new source on restart.
func (a *assessment) exclude(file *File, name, role string) string {
	if name == "" {
		return ""
	}
	root, relative, ok := a.resolve(name)
	if !ok {
		return ""
	}
	if root.ID != file.RootID {
		a.block("cross_root_output", name)
		return ""
	}
	if relative == file.Path {
		if role != "overwrite" {
			a.block("output_is_source", name)
		}
		return relative
	}
	key := strings.ToLower(root.ID + "/" + relative)
	owner := file.ID + "/" + relative
	if previous := a.exclusions[key]; previous != "" {
		if previous != owner {
			a.block("output_path_collision", name)
		}
		return relative
	}
	if a.paths[key] != "" {
		a.block("output_path_collision", name)
		return relative
	}
	a.exclusions[key] = owner
	file.Artifacts = append(file.Artifacts, Artifact{
		ID:     "legacy-artifact-" + digest([]byte(fmt.Sprintf("%s/%s", root.ID, relative))),
		RootID: root.ID, Path: relative, Role: "legacy_" + role,
	})
	a.Report.Totals.Exclusions++
	return relative
}
