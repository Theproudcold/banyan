package state

import (
	"errors"
	"testing"

	"banyan/desktop/internal/update"
	"banyan/internal/config"
)

func TestVerifiedUpdateSurvivesOfflineCheck(t *testing.T) {
	ready := UpdateStatus{Available: "v1.4.0", Notes: "新增任务统计"}
	if got := ready.checkFailed(update.ErrOffline); got.Available != ready.Available || got.Notes != ready.Notes || !got.Error || got.Checking {
		t.Fatalf("lost offline install option: %+v", got)
	}
	if got := ready.checkFailed(errors.New("checksum mismatch")); got.Available != "" || got.Notes != "" || !got.Error {
		t.Fatalf("invalid release offered: %+v", got)
	}
}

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
