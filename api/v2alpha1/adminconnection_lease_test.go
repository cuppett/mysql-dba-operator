package v2alpha1

import (
	"testing"
	"time"
)

// T3: leaseTimeout defaults to 24h, under 10s is refused, 60s is accepted.
func TestLeaseTimeoutParsing(t *testing.T) {
	tests := []struct {
		value  string
		want   time.Duration
		refuse bool
	}{
		{"", 24 * time.Hour, false},
		{"60s", 60 * time.Second, false},
		{"10s", 10 * time.Second, false},
		{"1m", time.Minute, false},
		{"24h", 24 * time.Hour, false},
		{"9s", 0, true},
		{"5s", 0, true},
		{"0s", 0, true},
		{"24", 0, true},
		{"soon", 0, true},
	}
	for _, tc := range tests {
		ac := &AdminConnection{Spec: AdminConnectionSpec{LeaseTimeout: tc.value}}
		got, err := ac.LeaseTimeout()
		if tc.refuse {
			if err == nil {
				t.Errorf("leaseTimeout %q accepted, want refusal", tc.value)
			}
			continue
		}
		if err != nil {
			t.Errorf("leaseTimeout %q refused: %v", tc.value, err)
		} else if got != tc.want {
			t.Errorf("leaseTimeout %q = %v, want %v", tc.value, got, tc.want)
		}
	}
}
