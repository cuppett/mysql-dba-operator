package orm

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestTombstoneKey(t *testing.T) {
	const clusterA = "11111111-2222-3333-4444-555555555555"
	const clusterB = "99999999-8888-7777-6666-555555555555"

	key := TombstoneKey(clusterA, "some_db")

	if len(key) != 36 {
		t.Errorf("TombstoneKey length = %d, want 36 (the uuid column size)", len(key))
	}
	if !strings.HasPrefix(key, "ts:") {
		t.Errorf("TombstoneKey = %q, want a ts: prefix", key)
	}
	if got := TombstoneKey(clusterA, "some_db"); got != key {
		t.Errorf("TombstoneKey not deterministic: %q then %q", key, got)
	}
	if TombstoneKey(clusterB, "some_db") == key {
		t.Error("TombstoneKey does not differ per cluster id")
	}
	if TombstoneKey(clusterA, "other_db") == key {
		t.Error("TombstoneKey does not differ per name")
	}
	if !IsTombstoneKey(key) {
		t.Errorf("IsTombstoneKey(%q) = false, want true", key)
	}
}

func TestIsTombstoneKeyRejectsOtherKeys(t *testing.T) {
	uid := uuid.New().String()
	for _, key := range []string{uid, CreateKey(uid), RenameKey(uid), "", "ts"} {
		if IsTombstoneKey(key) {
			t.Errorf("IsTombstoneKey(%q) = true, want false", key)
		}
	}
	// A tombstone key never collides with a real UID or an intent key.
	ts := TombstoneKey("cluster", "name")
	if ts == uid || ts == CreateKey(uid) || ts == RenameKey(uid) {
		t.Error("tombstone key collides with a UID or intent key")
	}
}
