package state

import (
	"context"
	"errors"
	"time"

	"banyan/desktop/internal/update"
	"banyan/internal/version"
)

type UpdateStatus struct {
	Checking, Installing, Restart bool
	Available, Notes, Message     string
	Error                         bool
}

type updateState struct {
	pkg    update.Package
	cancel context.CancelFunc
}

// Called once by the GUI after loading preferences. MCP subprocesses never
// check for updates and a slow network request never holds the settings lock.
func (s *AppStore) StartUpdates() {
	if !update.Stable(version.Version) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	s.wg.Go(func() {
		ticker := time.NewTicker(12 * time.Hour)
		defer ticker.Stop()
		for {
			s.CheckUpdates(true)
			select {
			case <-s.ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (s *AppStore) SetAutoUpdate(enabled bool) {
	s.run(func() error {
		prefs := s.Snapshot().Prefs
		prefs.DisableAutoUpdate = !enabled
		if err := s.paths.SaveDesktop(prefs); err != nil {
			return err
		}
		s.mu.Lock()
		s.snap.Prefs.DisableAutoUpdate = !enabled
		if !enabled && s.updates.cancel != nil {
			s.updates.cancel()
		}
		s.mu.Unlock()
		if enabled {
			s.CheckUpdates(true)
		}
		return nil
	})
}

func (s *AppStore) CheckUpdates(auto bool) {
	s.checkUpdates(auto)
}

func (s *AppStore) checkUpdates(auto bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.snap.Update
	if s.closing || current.Checking || current.Installing || current.Restart ||
		(auto && (s.snap.Prefs.DisableAutoUpdate || s.snap.LoadFailed || !s.snap.Ready)) {
		return false
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.updates.cancel = cancel
	s.snap.Update = UpdateStatus{Checking: true, Message: "正在检查更新…"}
	s.changedLocked()
	s.wg.Go(func() {
		defer cancel()
		pkg, err := update.Fetch(ctx, version.Version, func(tag string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.snap.Update.Message = "正在下载并校验 " + tag + "…"
			s.changedLocked()
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		s.updates.cancel = nil
		switch {
		case ctx.Err() != nil:
			s.snap.Update = current
		case err != nil:
			s.snap.Update = current.checkFailed(err)
		case pkg.Version == "":
			s.snap.Update = UpdateStatus{Message: "已是最新版本"}
		default:
			s.updates.pkg = pkg
			s.snap.Update = UpdateStatus{Available: pkg.Version, Notes: pkg.Notes, Message: pkg.Version + " 已下载并通过校验"}
		}
		s.changedLocked()
	})
	return true
}

func (u UpdateStatus) checkFailed(err error) UpdateStatus {
	result := UpdateStatus{Error: true, Message: err.Error()}
	// A connection failure does not invalidate a previously verified package.
	// Installation rechecks the cached bytes before replacing the executable.
	if u.Available != "" && errors.Is(err, update.ErrOffline) {
		result.Available = u.Available
		result.Notes = u.Notes
		result.Message += "。仍可安装已下载的 " + u.Available
	}
	return result
}

func (s *AppStore) InstallUpdate(confirmed string) {
	s.installUpdate(confirmed)
}

func (s *AppStore) installUpdate(confirmed string) bool {
	return s.tryRun(func() error {
		s.mu.Lock()
		pkg := s.updates.pkg
		status := s.snap.Update
		if confirmed == "" || status.Available != confirmed || pkg.Version != confirmed || status.Checking || status.Restart || s.snap.Submitting || s.snap.SSHBusy {
			s.mu.Unlock()
			return errors.New("当前无法重启更新，请稍后重试")
		}
		s.snap.Update = UpdateStatus{Installing: true, Message: "正在安装更新…"}
		s.changedLocked()
		s.mu.Unlock()
		configPath := ""
		if !s.paths.AllowEnv {
			configPath = s.paths.Core
		}
		reserve := func() (func(), error) {
			if s.runtime == nil {
				return func() {}, nil
			}
			return s.runtime.ReserveRestart()
		}
		err := pkg.Install(s.ctx, configPath, reserve)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			status.Error = true
			status.Message = err.Error()
			s.snap.Update = status
		} else {
			s.snap.Update = UpdateStatus{Restart: true}
		}
		s.changedLocked()
		return nil
	})
}
