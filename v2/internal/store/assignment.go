package store

import (
	"context"
	"encoding/json"
	"slices"

	"squeezarr/v2/internal/media"
)

// Offer describes the currently available worker and device slots.
type Offer struct {
	WorkerID       string
	Session        string
	Roots          []string
	Encoders       []string
	Software       []media.Format
	Devices        []media.Device
	Overwrite      bool
	MaxSourceBytes int64
}

type assignment struct {
	id, root          string
	size, revision    int64
	primary, fallback string
	worker, session   string
	plan              media.Plan
	selected          string
}

type queuePosition struct {
	priority, created int64
	id                string
}

// Compare all available workers for each job before accepting CPU fallback.
// The reader pages past unmatched work without holding the SQLite writer.
// claim repeats every admission check and binds the exact input plans.
func (s *Store) ClaimEncode(ctx context.Context, offers ...Offer) (*Task, error) {
	if len(offers) == 0 {
		return nil, nil
	}
	rows, err := s.reader.QueryContext(ctx, "SELECT id FROM workers WHERE paused")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paused := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		paused[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	available := make([]Offer, 0, len(offers))
	for _, o := range offers {
		if o.WorkerID != "" && !paused[o.WorkerID] && len(o.Roots) > 0 && o.MaxSourceBytes > 0 {
			available = append(available, o)
		}
	}
	if len(available) == 0 {
		return nil, nil
	}
	after := queuePosition{priority: -1}
	for {
		choice, more, err := s.nextAssignment(ctx, available, &after)
		if err != nil {
			return nil, err
		}
		if choice != nil {
			return s.claim(ctx, Transcode, choice.worker, choice)
		}
		if !more {
			return nil, nil
		}
	}
}

const assignmentPage = 128

func (s *Store) nextAssignment(ctx context.Context, offers []Offer, after *queuePosition) (*assignment, bool, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT j.id,j.priority,j.created_at,j.revision,j.root_id,f.bytes,j.plan,coalesce(j.fallback,'')
`+claimable+`
    AND (j.priority,j.created_at,j.id)>(?,?,?)
    ORDER BY j.priority,j.created_at,j.id LIMIT ?`, Transcode, s.now(), "", after.priority, after.created, after.id, assignmentPage)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	resolved := make(map[string][]selection)
	count := 0
	for rows.Next() {
		var a assignment
		if err := rows.Scan(&a.id, &after.priority, &after.created, &a.revision, &a.root, &a.size, &a.primary, &a.fallback); err != nil {
			return nil, false, err
		}
		after.id = a.id
		count++
		for _, raw := range []string{a.primary, a.fallback} {
			if raw == "" {
				continue
			}
			choices, ok := resolved[raw]
			if !ok {
				var plan media.Plan
				if err := json.Unmarshal([]byte(raw), &plan); err != nil {
					return nil, false, err
				}
				choices = resolveOffers(plan, offers)
				resolved[raw] = choices
			}
			for _, choice := range choices {
				o := choice.offer
				if a.size <= 0 || a.size > o.MaxSourceBytes || !slices.Contains(o.Roots, a.root) {
					continue
				}
				selected, err := json.Marshal(choice.plan)
				if err != nil {
					return nil, false, err
				}
				a.worker, a.session, a.plan, a.selected = o.WorkerID, o.Session, choice.plan, string(selected)
				return &a, false, nil
			}
		}
	}
	return nil, count == assignmentPage, rows.Err()
}

type selection struct {
	offer Offer
	plan  media.Plan
}

// A worker can verify multiple backends for the same GPU. The media policy
// chooses the exact encoder and depth, while hardware wins ties across hosts.
func resolveOffers(plan media.Plan, offers []Offer) []selection {
	var hardware, software []selection
	for _, o := range offers {
		if plan.OutputMode != media.Adjacent && !o.Overwrite {
			continue
		}
		selected, ok := media.Resolve(plan, o.WorkerID, o.Encoders, o.Software, o.Devices)
		if !ok {
			continue
		}
		if selected.DeviceID != "" {
			hardware = append(hardware, selection{o, selected})
		} else {
			software = append(software, selection{o, selected})
		}
	}
	return append(hardware, software...)
}
