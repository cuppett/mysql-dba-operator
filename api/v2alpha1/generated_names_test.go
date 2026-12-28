package v2alpha1

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	uidA = "11111111-2222-4333-8444-555555555555"
	uidB = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
)

func TestGeneratedSuffix(t *testing.T) {
	a := generatedSuffix(uidA)
	if len(a) != 10 {
		t.Fatalf("suffix length = %d, want 10 (%q)", len(a), a)
	}
	for _, r := range a {
		if !(r >= 'a' && r <= 'z' || r >= '2' && r <= '7') {
			t.Fatalf("suffix %q contains %q, outside [a-z2-7]", a, r)
		}
	}
	if got := generatedSuffix(uidA); got != a {
		t.Fatalf("not deterministic: %q then %q", a, got)
	}
	if got := generatedSuffix(uidB); got == a {
		t.Fatalf("different UIDs produced the same suffix %q", a)
	}
	if got := generatedSuffix(""); got != "" {
		t.Fatalf("empty UID suffix = %q, want empty", got)
	}
}

func TestGeneratedNames(t *testing.T) {
	db := GeneratedDatabaseName("orders", uidA)
	if db != "orders-"+generatedSuffix(uidA) || !strings.HasPrefix(db, "orders-") {
		t.Fatalf("generated database name = %q", db)
	}
	if GeneratedDatabaseName("orders", "") != "" || GeneratedUsername("app", "") != "" {
		t.Fatal("empty UID must yield empty name")
	}
	// Max-length bases land exactly on the server limits.
	if got := len(GeneratedDatabaseName(strings.Repeat("d", 53), uidA)); got != 64 {
		t.Fatalf("max baseName database name length = %d, want 64", got)
	}
	if got := len(GeneratedUsername(strings.Repeat("u", 21), uidA)); got != 32 {
		t.Fatalf("max baseName username length = %d, want 32", got)
	}
	// Same base, different UID: different names.
	if GeneratedDatabaseName("orders", uidA) == GeneratedDatabaseName("orders", uidB) {
		t.Fatal("same baseName, different UIDs, same name")
	}
}

func TestEffectiveNames(t *testing.T) {
	db := &Database{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uidA)}, Spec: DatabaseSpec{Name: "explicit"}}
	if got := db.EffectiveName(); got != "explicit" {
		t.Fatalf("explicit EffectiveName = %q", got)
	}
	db.Spec = DatabaseSpec{BaseName: "orders"}
	if got := db.EffectiveName(); got != GeneratedDatabaseName("orders", uidA) {
		t.Fatalf("generated EffectiveName = %q", got)
	}
	u := &DatabaseUser{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uidB)}, Spec: DatabaseUserSpec{Username: "explicit"}}
	if got := u.EffectiveUsername(); got != "explicit" {
		t.Fatalf("explicit EffectiveUsername = %q", got)
	}
	u.Spec = DatabaseUserSpec{BaseName: "app"}
	if got := u.EffectiveUsername(); got != GeneratedUsername("app", uidB) {
		t.Fatalf("generated EffectiveUsername = %q", got)
	}
}
