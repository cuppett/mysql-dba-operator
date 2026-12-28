package main

import (
	"slices"
	"strings"
	"testing"
)

func TestParseWatchNamespaces(t *testing.T) {

	tests := []struct {
		value   string
		want    []string
		wantErr bool
	}{
		{value: "", want: nil},
		{value: "  ", want: nil},
		{value: "one", want: []string{"one"}},
		{value: " one , two,one", want: []string{"one", "two"}},
		{value: ",", wantErr: true},
		{value: "one,", wantErr: true},
		{value: "one,,two", wantErr: true},
		{value: "one,Not_A_Namespace", wantErr: true},
		{value: "one;two", wantErr: true},
	}

	for _, test := range tests {
		got, err := parseWatchNamespaces(test.value)
		if (err != nil) != test.wantErr {
			t.Errorf("%q: error = %v, wanted an error: %v", test.value, err, test.wantErr)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%q: got %q, want %q", test.value, got, test.want)
		}
	}
}

func TestResolveAdminNamespace(t *testing.T) {

	tests := []struct {
		name     string
		flag     string
		variable string
		want     string
		wantErr  []string
	}{
		{name: "the flag is used when the two differ", flag: "from-flag", variable: "operator-system", want: "from-flag"},
		{name: "space around both values is ignored", flag: " from-flag\n", variable: " operator-system ", want: "from-flag"},
		{
			name: "the flag is required", variable: "operator-system",
			wantErr: []string{"--admin-namespace"},
		},
		{
			name: "a blank flag is not set", flag: "  ", variable: "operator-system",
			wantErr: []string{"--admin-namespace"},
		},
		{
			name: "the operator's namespace is required", flag: "from-flag",
			wantErr: []string{"operator's own namespace is unknown", "NAMESPACE", "Downward API"},
		},
		{
			name: "a blank operator's namespace is not set", flag: "from-flag", variable: " \n",
			wantErr: []string{"operator's own namespace is unknown", "NAMESPACE", "Downward API"},
		},
		{
			name: "the flag cannot be the operator's namespace", flag: "same", variable: "same",
			wantErr: []string{`--admin-namespace "same"`, `NAMESPACE="same"`, "operator's own namespace", "must differ"},
		},
		{
			name: "trimmed values that match collide", flag: " same ", variable: "same\n",
			wantErr: []string{"--admin-namespace", "operator's own namespace", "must differ"},
		},
		{
			name: "the flag names no namespace", flag: "Not_A_Namespace", variable: "operator-system",
			wantErr: []string{"--admin-namespace", "not a namespace name"},
		},
		{
			name: "the operator's namespace names no namespace", flag: "from-flag", variable: "a/b",
			wantErr: []string{"NAMESPACE", "not a namespace name"},
		},
		{
			name: "labels are lowercase, so values differing only in case are rejected",
			flag: "Admin", variable: "admin",
			wantErr: []string{"--admin-namespace", "not a namespace name"},
		},
		{
			name: "an uppercase operator namespace is rejected too",
			flag: "admin", variable: "Admin",
			wantErr: []string{"NAMESPACE", "not a namespace name"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			getenv := func(name string) string {
				if name == "NAMESPACE" {
					return test.variable
				}
				return ""
			}

			got, err := resolveAdminNamespace(test.flag, getenv)
			if len(test.wantErr) == 0 {
				if err != nil {
					t.Fatalf("error = %v, want none", err)
				}
				if got != test.want {
					t.Errorf("got %q, want %q", got, test.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("got %q, wanted an error", got)
			}
			for _, want := range test.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}
