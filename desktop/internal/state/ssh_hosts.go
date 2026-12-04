package state

import (
	"context"
	"maps"
	"slices"
	"strings"

	"banyan/desktop/internal/client"
	"banyan/internal/sshhost"
)

func cloneSSH(snap *AppSnapshot) {
	snap.SSHHosts = copySlice(snap.SSHHosts)
	for i := range snap.SSHHosts {
		host := &snap.SSHHosts[i]
		host.Config.Capabilities = copySlice(host.Config.Capabilities)
		host.Config.Plugins = copySlice(host.Config.Plugins)
		host.Config.AllowedTransferRoots = copySlice(host.Config.AllowedTransferRoots)
		host.Config.Labels = maps.Clone(host.Config.Labels)
		host.RemoteTools = copySlice(host.RemoteTools)
		host.RecentStderr = copySlice(host.RecentStderr)
	}
	snap.SSHConfigEntries = copySlice(snap.SSHConfigEntries)
	for i := range snap.SSHConfigEntries {
		entry := &snap.SSHConfigEntries[i]
		entry.IdentityFiles = copySlice(entry.IdentityFiles)
	}
	if snap.SSHTestResult != nil {
		result := *snap.SSHTestResult
		result.RemoteTools = copySlice(result.RemoteTools)
		snap.SSHTestResult = &result
	}
}

func (s *AppStore) pollSSHHosts(ctx context.Context, api *client.API, revision, sshRevision uint64) {
	result, err := api.SSHHosts(ctx)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closing && revision == s.responseRevision && sshRevision == s.sshRevision && !s.snap.SSHBusy {
		s.snap.SSHHosts, s.snap.SSHSettings = result.Hosts, result.Settings
		s.changedLocked()
	}
}

func (s *AppStore) LoadSSHConfig() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.api == nil || s.snap.Connection != Connected {
		return
	}
	s.sshConfigRevision++
	revision, api := s.sshConfigRevision, s.api
	s.snap.SSHConfigError = ""
	s.changedLocked()
	s.wg.Go(func() {
		entries, err := api.SSHConfigEntries(s.ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || api != s.api || revision != s.sshConfigRevision {
			return
		}
		s.snap.SSHConfigEntries = entries
		if err != nil {
			s.snap.SSHConfigError = err.Error()
		}
		s.changedLocked()
	})
}

func (s *AppStore) TestSSHHost(req sshhost.TestRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sshAvailableLocked() || s.snap.SSHBusy {
		return
	}
	s.clearSSHTestLocked()
	ctx, cancel := context.WithCancel(s.ctx)
	s.cancelSSHTest = cancel
	revision, api := s.sshTestRevision, s.api
	s.snap.SSHTestBusy = true
	s.changedLocked()
	s.wg.Go(func() {
		defer cancel()
		result, err := api.TestSSHHost(ctx, req)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closing || api != s.api || revision != s.sshTestRevision {
			return
		}
		s.cancelSSHTest, s.snap.SSHTestBusy = nil, false
		if err != nil {
			s.snap.SSHTestError = err.Error()
		} else {
			s.snap.SSHTestResult, s.snap.SSHTestError = &result, result.Error
		}
		s.changedLocked()
	})
}

func (s *AppStore) ClearSSHTest() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearSSHTestLocked()
	s.changedLocked()
}

func (s *AppStore) clearSSHTestLocked() {
	s.sshTestRevision++
	if s.cancelSSHTest != nil {
		s.cancelSSHTest()
		s.cancelSSHTest = nil
	}
	s.snap.SSHTestBusy, s.snap.SSHTestResult, s.snap.SSHTestError = false, nil, ""
}

func (s *AppStore) sshAvailableLocked() bool {
	return !s.closing && s.api != nil && s.snap.Connection == Connected && !s.snap.Busy
}

// The returned function publishes a successful mutation while holding the store lock.
func (s *AppStore) runSSH(operation func(*client.API) (func(), error), onSuccess func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sshAvailableLocked() || s.snap.SSHBusy {
		return
	}
	api := s.api
	s.sshRevision++
	revision := s.sshRevision
	s.snap.SSHBusy, s.snap.Notice = true, Notice{}
	s.changedLocked()
	s.wg.Go(func() {
		publish, err := operation(api)
		s.mu.Lock()
		if s.closing || s.api != api || revision != s.sshRevision {
			s.mu.Unlock()
			return
		}
		s.sshRevision++
		s.snap.SSHBusy = false
		if err != nil {
			s.snap.Notice = Notice{Message: err.Error(), Error: true}
		} else if publish != nil {
			publish()
		}
		s.changedLocked()
		s.mu.Unlock()
		if err == nil && onSuccess != nil {
			onSuccess()
		}
		s.refresh()
	})
}

func (s *AppStore) SaveSSHHost(editID string, req sshhost.HostMutationRequest, onSuccess func()) {
	s.runSSH(func(api *client.API) (func(), error) {
		var host sshhost.HostView
		var err error
		if editID == "" {
			host, err = api.CreateSSHHost(s.ctx, req)
		} else {
			host, err = api.UpdateSSHHost(s.ctx, editID, req)
		}
		return func() {
			hosts := copySlice(s.snap.SSHHosts)
			i := slices.IndexFunc(hosts, func(item sshhost.HostView) bool { return item.Config.ID == host.Config.ID })
			if i >= 0 {
				hosts[i] = host
			} else {
				hosts = append(hosts, host)
			}
			s.snap.SSHHosts = hosts
		}, err
	}, onSuccess)
}

func (s *AppStore) DeleteSSHHost(id string, cleanupRemote bool) {
	s.runSSH(func(api *client.API) (func(), error) {
		err := api.DeleteSSHHost(s.ctx, id, cleanupRemote)
		return func() {
			s.snap.SSHHosts = slices.DeleteFunc(copySlice(s.snap.SSHHosts), func(host sshhost.HostView) bool {
				return host.Config.ID == id
			})
		}, err
	}, nil)
}

func (s *AppStore) ConnectSSHHost(id string) {
	s.runSSH(func(api *client.API) (func(), error) { return nil, api.ConnectSSHHost(s.ctx, id) }, nil)
}

func (s *AppStore) DisconnectSSHHost(id string) {
	s.runSSH(func(api *client.API) (func(), error) { return nil, api.DisconnectSSHHost(s.ctx, id) }, nil)
}

func (s *AppStore) RedeploySSHHost(id string) {
	s.runSSH(func(api *client.API) (func(), error) { return nil, api.RedeploySSHHost(s.ctx, id) }, nil)
}

func (s *AppStore) SaveSSHDefaultMirror(url string) {
	s.runSSH(func(api *client.API) (func(), error) {
		settings, err := api.UpdateSSHSettings(s.ctx, strings.TrimSpace(url))
		return func() { s.snap.SSHSettings = settings }, err
	}, nil)
}
