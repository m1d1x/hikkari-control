package entry

import (
	"context"
	"fmt"

	"github.com/m1d1x/hikkari-control/internal/db"
)

// A machine that carries the cascade is not the antiblock detector's to judge
// nor the mechanic's to evict. Two kinds:
//
//   - a border point (trunk_entries.points, pipe_points; hikkari-client
//     plans/2026-11-19-border-forwarders.md): it forwards the entries' trunk
//     to the core and answers nobody else, so a probe or a subscriber dialling
//     its old relay port reads it as banned while the people's trunk through
//     it is fine;
//   - a box whose relay lends its keys to another live relay
//     (entry_relays.keys_from, migration 071): the core's keys are the grants
//     on that relay, so revoking them on suspicion takes every person off the
//     core behind it, on every entry at once.
//
// 28.11 21:16 UTC both held for unl1: the testers' old direct profiles to
// unl1-2:443, dead since unl1 became a point, reported server_down through
// downdetector; the detector read it as ip_banned, evict_box revoked the seven
// testers' grants on unl1-2, and aeznl1-1 and ude1-1, which take their keys
// from it, answered the cascade «authentication failed, 404» for twelve hours
// (hikkari-client plans/research/2026-11-29-unl1-evicted-cascade-keys.md).
//
// Their health is the trunk's to judge (cascadewatch, the point layer and the
// owner's alarms «точка молчит»), and taking one out is the operator's step
// (entry-box border-forward, retire).
const cascadeCarriers = `
	SELECT unnest(points) FROM trunk_entries
	UNION SELECT unnest(pipe_points) FROM trunk_entries
	UNION SELECT src.box FROM entry_relays src
	      JOIN entry_relays d ON d.keys_from = src.id
	      WHERE d.status <> 'dead' AND d.box <> src.box`

// cascadeCarriersOf is the set of machines that carry the cascade now.
func cascadeCarriersOf(ctx context.Context, q db.DBTX) (map[string]bool, error) {
	rows, err := q.Query(ctx, cascadeCarriers)
	if err != nil {
		return nil, fmt.Errorf("entry: cascade carriers: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var box string
		if err := rows.Scan(&box); err != nil {
			return nil, err
		}
		out[box] = true
	}
	return out, rows.Err()
}

// cascadeCarrierNote is what an incident on such a machine closes with, and
// what an eviction of one is refused with.
const cascadeCarrierNote = "машина держит каскад (точка перехода или ключи ядра): её судит магистраль, а не пробы релея"
