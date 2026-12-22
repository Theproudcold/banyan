package state

import (
	"context"
	"errors"
	"reflect"

	"banyan/desktop/internal/host"
	"banyan/internal/hub"
)

// A runtime can be replaced while requests are in flight. Never wait on a
// reconfiguration that may itself be waiting for HTTP shutdown.
func (s *AppStore) management(runtime *host.Runtime) hub.Option {
	busy := errors.New("桌面服务忙碌或已更换，请刷新后重试")
	current := func() bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return !s.closing && s.runtime == runtime
	}
	configure := func(edit func(*hub.Settings) error) (hub.Settings, error) {
		if !s.configMu.TryLock() {
			return hub.Settings{}, busy
		}
		defer s.configMu.Unlock()
		if !current() {
			return hub.Settings{}, busy
		}
		previous := s.core.Offload
		settings, err := runtime.ManageSettings(edit)
		if err == nil && edit != nil && !reflect.DeepEqual(previous, settings.Offload) {
			notice := s.syncConfiguredOffloadRules(settings.Offload)
			s.mu.Lock()
			s.snap.Notice = notice
			s.changedLocked()
			s.mu.Unlock()
		}
		return settings, err
	}
	system := func(ctx context.Context, req hub.SystemRequest) (any, error) {
		if !current() {
			return nil, busy
		}
		snap := s.Snapshot()
		if req.Action == "status" {
			return map[string]any{"kind": "desktop", "update": snap.Update, "busy": snap.Busy, "worker_enabled": snap.Prefs.LocalWorker, "notice": snap.Notice,
				"actions": []string{"check_update", "upgrade", "restart", "start_worker", "stop_worker"}}, nil
		}
		if !s.configMu.TryLock() {
			return nil, busy
		}
		defer s.configMu.Unlock()
		if !current() || ctx.Err() != nil || snap.Busy || snap.Update.Installing || snap.Update.Restart {
			return nil, busy
		}
		var accepted bool
		switch req.Action {
		case "check_update":
			accepted = s.checkUpdates(false)
		case "upgrade":
			if req.Version == "" || req.Version != snap.Update.Available || snap.Update.Checking {
				return nil, errors.New("请先检查更新并确认已校验的版本号")
			}
			accepted = s.installUpdate(req.Version)
		case "restart":
			accepted = s.restartLocal()
		case "start_worker", "stop_worker":
			accepted = s.setLocalWorkerEnabled(req.Action == "start_worker")
		default:
			return nil, errors.New("当前桌面主机不支持此操作，请查看系统状态")
		}
		if !accepted {
			return nil, busy
		}
		return map[string]any{"accepted": true, "action": req.Action}, nil
	}
	return hub.WithManagement(configure, system)
}
