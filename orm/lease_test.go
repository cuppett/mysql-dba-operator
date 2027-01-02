package orm

import (
	"testing"
	"time"
)

// HasLease distinguishes a real lease from the epoch sentinel and
// zero value that stand for no lease (tombstones).
func TestHasLease(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	if HasLease(time.Time{}) {
		t.Error("zero lease reported as a real lease")
	}
	if HasLease(epochTime()) {
		t.Error("epoch lease reported as a real lease")
	}
	if !HasLease(now) {
		t.Error("real lease not reported as a real lease")
	}
}

// LeaseDue renews at half-life and for rows carrying no lease at all,
// so rows written before leases existed get stamped on a renewal pass.
func TestLeaseDue(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	timeout := 24 * time.Hour
	if !LeaseDue(epochTime(), now, timeout) {
		t.Error("epoch lease not due for renewal")
	}
	if !LeaseDue(time.Time{}, now, timeout) {
		t.Error("zero lease not due for renewal")
	}
	if !LeaseDue(now.Add(11*time.Hour), now, timeout) {
		t.Error("lease within half-life not due for renewal")
	}
	if LeaseDue(now.Add(13*time.Hour), now, timeout) {
		t.Error("lease beyond half-life reported due for renewal")
	}
	if !LeaseDue(now.Add(-time.Minute), now, timeout) {
		t.Error("expired lease not due for renewal")
	}
}

// LeaseExpired keeps its meaning for tombstones: a zero or epoch
// lease reads as expired. The takeover lease guard (controller) adds
// the row-kind distinction on top of this.
func TestLeaseExpiredUnchanged(t *testing.T) {
	now := time.Date(2026, 1, 3, 12, 0, 0, 0, time.UTC)
	if !LeaseExpired(time.Time{}, now) || !LeaseExpired(epochTime(), now) {
		t.Error("zero/epoch lease does not read as expired")
	}
	if LeaseExpired(now.Add(time.Hour), now) {
		t.Error("live lease reads as expired")
	}
	if !LeaseExpired(now.Add(-time.Hour), now) {
		t.Error("lapsed lease does not read as expired")
	}
}
