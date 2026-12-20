package sandbox

import (
	"path/filepath"
	"testing"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func TestSetupSettingsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspaces.sqlite")
	first, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := first.SetupSettings(t.Context())
	if initial != (v1.SetupSettings{}) || err != nil {
		t.Errorf("initial setup = %+v, %v; want zero state", initial, err)
	}
	want := v1.SetupSettings{Complete: true, PublicOrigin: "https://nightshift.example"}
	if err := first.SaveSetupSettings(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	if err := first.db.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := second.db.Close(); err != nil {
			t.Error(err)
		}
	})
	if got, err := second.SetupSettings(t.Context()); got != want || err != nil {
		t.Errorf("reopened setup = %+v, %v; want %+v", got, err, want)
	}
}
