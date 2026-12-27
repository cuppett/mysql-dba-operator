package main

import (
	"errors"
	"io/fs"
	"slices"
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

	missing := fs.ErrNotExist
	unreadable := errors.New("permission denied")

	tests := []struct {
		name     string
		flag     string
		variable string
		file     string
		fileErr  error
		want     string
		wantErr  bool
	}{
		{name: "the flag comes first", flag: "from-flag", variable: "from-env", file: "from-file", want: "from-flag"},
		{name: "then the variable", variable: "from-env", file: "from-file", want: "from-env"},
		{name: "then the service account", file: "from-file", want: "from-file"},
		{name: "a blank flag is unset", flag: "  ", variable: "from-env", want: "from-env"},
		{name: "a blank variable is unset", variable: " \n", file: "from-file", want: "from-file"},
		{name: "space around the file is ignored", file: " from-file\n", want: "from-file"},
		{name: "an unreadable file is not reached", flag: "from-flag", fileErr: unreadable, want: "from-flag"},
		{name: "nothing gives it", fileErr: missing, wantErr: true},
		{name: "an empty file gives nothing", file: "\n", wantErr: true},
		{name: "the file cannot be read", fileErr: unreadable, wantErr: true},
		{name: "the flag names no namespace", flag: "Not_A_Namespace", variable: "from-env", wantErr: true},
		{name: "the variable names no namespace", variable: "a/b", file: "from-file", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			getenv := func(name string) string {
				if name == "NAMESPACE" {
					return test.variable
				}
				return ""
			}
			readFile := func(path string) ([]byte, error) {
				if path != "/var/run/secrets/kubernetes.io/serviceaccount/namespace" {
					t.Errorf("read %s", path)
				}
				if test.fileErr == nil && test.file == "" {
					return nil, missing
				}
				return []byte(test.file), test.fileErr
			}

			got, err := resolveAdminNamespace(test.flag, getenv, readFile)
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wanted an error: %v", err, test.wantErr)
			}
			if got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}
