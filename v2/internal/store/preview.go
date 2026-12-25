package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path"
	"strconv"
	"sync"

	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/media"
)

// Retain only aggregate counts, never full reports or library paths. Invalid
// entries cannot be reused once the catalog or settings revision changes.
type previewTotals struct{ total, matched int64 }
type previewCache struct {
	mu      sync.Mutex
	entries map[string]previewTotals
}

func (c *previewCache) get(key string) (previewTotals, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	totals, ok := c.entries[key]
	return totals, ok
}

func (c *previewCache) put(key string, totals previewTotals) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= 32 {
		c.entries = make(map[string]previewTotals)
	}
	c.entries[key] = totals
}

func (s *Store) Preview(ctx context.Context, roots []config.Root, p media.Profile, f Filter) (PreviewPage, error) {
	result := PreviewPage{Page: Page[PreviewItem]{Items: []PreviewItem{}}}
	limit, err := f.pageSize()
	if err != nil {
		return result, err
	}
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	settings, err := readSettings(ctx, tx)
	if err != nil {
		return result, err
	}
	// Evaluate this candidate as enabled, including conflict detection against
	// other enabled overwrite rules. An existing ID is replaced, not duplicated.
	p.Enabled = true
	profiles := []media.Profile{p}
	if p.OutputMode == media.Overwrite {
		for _, other := range settings.Profiles {
			if other.ID != p.ID && other.OutputMode == media.Overwrite && other.Enabled {
				profiles = append(profiles, other)
			}
		}
	}
	matcher, err := media.Compile(profiles)
	if err != nil {
		return result, ErrInvalidProfile
	}
	prefix := map[string]string{}
	for _, r := range roots {
		prefix[r.ID] = r.VirtualPath
	}
	data, err := json.Marshal(struct {
		Profiles []media.Profile
		Prefixes map[string]string
	}{profiles, prefix})
	if err != nil {
		return result, ErrInvalidProfile
	}
	var version int64
	if err := tx.QueryRowContext(ctx, "SELECT revision FROM catalog_version").Scan(&version); err != nil {
		return result, err
	}
	key := "preview/" + fingerprint(string(data)) + "/" + strconv.FormatInt(version, 10)
	c, err := f.cursor(key)
	if err != nil {
		return result, err
	}
	counts, cached := s.preview.get(key)
	// First request streams each version once. Subsequent pages for this
	// snapshot only need to load the next page of facts.
	query := "SELECT id,root_id,path,facts FROM files WHERE removed_at=0"
	var args []any
	if cached {
		query += " AND id>? ORDER BY id LIMIT ?"
		args = []any{c.ID, limit + 1}
	} else {
		query += " ORDER BY id"
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var item PreviewItem
		var root string
		var raw []byte
		if err := rows.Scan(&item.ID, &root, &item.Path, &raw); err != nil {
			return result, err
		}
		item.Path = path.Join(prefix[root], item.Path)
		switch {
		case prefix[root] == "":
			item.Reasons = []string{"root_unavailable"}
		case len(raw) == 0:
			item.Reasons = []string{"unprobed"}
		default:
			var facts media.Facts
			if err := json.Unmarshal(raw, &facts); err != nil {
				return result, err
			}
			for _, decision := range matcher.Preview(item.Path, facts) {
				if decision.ProfileID == p.ID {
					item.Matched, item.Reasons = decision.Matched, decision.Reasons
					break
				}
			}
		}
		if !cached {
			counts.total++
			if item.Matched {
				counts.matched++
			}
		}
		if item.ID <= c.ID {
			continue
		}
		if len(result.Items) < limit {
			result.Items = append(result.Items, item)
		} else if result.Next == "" {
			result.Next = f.next(key, "", result.Items[limit-1].ID)
		}
	}
	if err = rows.Err(); err != nil {
		return result, err
	}
	if !cached {
		s.preview.put(key, counts)
	}
	result.Total, result.Matched = counts.total, counts.matched
	return result, nil
}
