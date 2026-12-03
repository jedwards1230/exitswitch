package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	for _, id := range []string{"nl", "jp"} {
		if err := Save(path, id); err != nil {
			t.Fatalf("Save(%q): %v", id, err)
		}
		got, err := Load(path)
		if err != nil || got != id {
			t.Fatalf("Load = %q, %v, want %q", got, err, id)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"id\":\"jp\"}\n" {
		t.Errorf("state file = %q", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("directory holds %d entries, want only the state file (no temp leftovers)", len(entries))
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name    string
		content *string
		want    string
		wantErr bool
	}{
		{name: "missing file", content: nil, want: ""},
		{name: "valid", content: ptr(`{"id":"ca"}`), want: "ca"},
		{name: "malformed", content: ptr(`{"id":`), wantErr: true},
		{name: "empty object", content: ptr(`{}`), want: ""},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, "s"+string(rune('a'+i))+".json")
			if tc.content != nil {
				if err := os.WriteFile(path, []byte(*tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Load(path)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Errorf("Load = %q, %v; want %q (err %v)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestSaveFailsWithoutDirectory(t *testing.T) {
	if err := Save(filepath.Join(t.TempDir(), "missing", "state.json"), "nl"); err == nil {
		t.Error("Save into a missing directory should fail")
	}
}

func ptr(s string) *string { return &s }
