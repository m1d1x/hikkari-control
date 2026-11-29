package entry

import (
	"context"
	"errors"
	"testing"
)

// 28.11 21:16 UTC: the testers' dead direct profiles to unl1-2 read as
// ip_banned, evict_box revoked their grants on it, and the cores that take
// their keys from unl1-2 refused the cascade for twelve hours. A relay that
// lends its keys to another live relay is not judged by its probes and not
// evicted.
func TestAKeySourceOfACoreIsNeitherJudgedNorEvicted(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	source, _ := h.box()
	src := h.relay(source, KindPersonal)
	h.admit(src)
	coreBox, _ := h.box()
	core := h.relay(coreBox, KindPersonal)
	h.admit(core)
	if _, err := h.pool.Exec(ctx, `UPDATE entry_relays SET keys_from = (SELECT id FROM entry_relays WHERE name = $2) WHERE name = $1`, core, src); err != nil {
		t.Fatal(err)
	}

	h.svc.SetVerdicts(&fakeVerdicts{v: RelayVerdicts{src: "ip_banned"}})
	cleanIncidents(t, h, source)
	if _, _, err := h.svc.Detect(ctx); err != nil {
		t.Fatalf("detect: %v", err)
	}
	if inc, ok := incidentOnBox(t, h, source); ok {
		t.Fatalf("the key source of a core got an incident: %s %s", inc.Cause, inc.Advice)
	}

	if _, _, err := h.svc.SuspectBox(ctx, source, CauseIPBanned); !errors.Is(err, ErrRejected) {
		t.Fatalf("evicting the key source of a core: err = %v, want a refusal", err)
	}
	var status string
	if err := h.pool.QueryRow(ctx, `SELECT status FROM entry_relays WHERE name = $1`, src).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != StatusAlive {
		t.Fatalf("the key source is %s after a refused eviction, want alive", status)
	}

	// Once nothing takes its keys any more it is an ordinary relay again.
	if _, err := h.pool.Exec(ctx, `UPDATE entry_relays SET keys_from = NULL WHERE name = $1`, core); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.svc.Detect(ctx); err != nil {
		t.Fatalf("detect: %v", err)
	}
	if _, ok := incidentOnBox(t, h, source); !ok {
		t.Fatal("an ordinary banned relay got no incident")
	}
}

// A border point forwards the entries' trunk and answers nobody else: what its
// old relay's probes say is not about it. An incident it had before it became
// a point closes with that reason, not with «the machine left the pool».
func TestABorderPointIsJudgedByTheTrunkAlone(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	point, _ := h.box()
	relay := h.relay(point, KindPersonal)
	h.admit(relay)

	h.svc.SetVerdicts(&fakeVerdicts{v: RelayVerdicts{relay: "ip_banned"}})
	cleanIncidents(t, h, point)
	if _, _, err := h.svc.Detect(ctx); err != nil {
		t.Fatalf("detect: %v", err)
	}
	before, ok := incidentOnBox(t, h, point)
	if !ok {
		t.Fatal("no incident on a banned relay before the box became a point")
	}

	entryBox, _ := h.box()
	coreBox, _ := h.box()
	if _, err := h.pool.Exec(ctx, `INSERT INTO trunk_entries (entry_box, exit_box, forward, members, points)
		VALUES ($1, $2, '{"8443": 443}', 32, ARRAY[$3])`, entryBox, coreBox, point); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM trunk_entries WHERE entry_box = $1`, entryBox)
	})

	if _, _, err := h.svc.Detect(ctx); err != nil {
		t.Fatalf("detect: %v", err)
	}
	after, err := h.svc.Incident(ctx, before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != IncidentResolved || after.Outcome != cascadeCarrierNote {
		t.Fatalf("incident on the point is %s %q, want resolved with the cascade's note", after.Status, after.Outcome)
	}
	if _, _, err := h.svc.SuspectBox(ctx, point, CauseIPBanned); !errors.Is(err, ErrRejected) {
		t.Fatalf("evicting a border point: err = %v, want a refusal", err)
	}
}

func cleanIncidents(t *testing.T, h *harness, box string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := h.pool.Exec(context.Background(), `DELETE FROM entry_incidents WHERE box = $1`, box); err != nil {
			t.Errorf("clean up incidents: %v", err)
		}
	})
}

// incidentOnBox is the open or acting incident on box, if any.
func incidentOnBox(t *testing.T, h *harness, box string) (Incident, bool) {
	t.Helper()
	incidents, err := h.svc.Incidents(context.Background(), 200)
	if err != nil {
		t.Fatalf("incidents: %v", err)
	}
	for _, inc := range incidents {
		if inc.Box == box && (inc.Status == IncidentOpen || inc.Status == IncidentActing) {
			return inc, true
		}
	}
	return Incident{}, false
}
