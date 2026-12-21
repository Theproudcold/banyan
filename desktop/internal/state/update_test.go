package state

import (
	"banyan/internal/config"
	"testing"
)

func TestAutoUpdatePreference(t *testing.T) {
	paths := testConfigPaths(t)
	original := writeCoreFixture(t, paths.Core, config.Defaults())
	s := New(paths, nil)
	t.Cleanup(s.Close)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return s.Ready && !s.Busy })
	if s.Snapshot().Prefs.DisableAutoUpdate {
		t.Fatal("disabled by default")
	}
	s.SetAutoUpdate(false)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy && s.Prefs.DisableAutoUpdate })
	s.CheckUpdates(true)
	if s.Snapshot().Update != (UpdateStatus{}) {
		t.Fatal("background check not disabled")
	}
	s.SaveDesktopPrefs(false, true, true)
	waitSnapshot(t, s, func(s AppSnapshot) bool { return !s.Busy })
	if prefs, err := paths.LoadDesktop(); err != nil || !prefs.DisableAutoUpdate {
		t.Fatal("update preference lost", err)
	}
	assertFileBytes(t, paths.Core, original)
}
