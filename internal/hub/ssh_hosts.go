package hub

import (
	"errors"
	"net/http"
	"strconv"

	"banyan/internal/sshhost"
)

func (hub *Hub) registerSSHHostRoutes(api *http.ServeMux) {
	api.HandleFunc("GET /api/ssh-hosts", hub.listSSHHosts)
	api.HandleFunc("GET /api/ssh-hosts/settings", hub.getSSHHostSettings)
	api.HandleFunc("PUT /api/ssh-hosts/settings", hub.updateSSHHostSettings)
	api.HandleFunc("GET /api/ssh-hosts/ssh-config", hub.listSSHConfig)
	api.HandleFunc("POST /api/ssh-hosts/test", hub.testSSHHost)
	api.HandleFunc("POST /api/ssh-hosts", hub.mutateSSHHost)
	api.HandleFunc("PUT /api/ssh-hosts/{id}", hub.mutateSSHHost)
	api.HandleFunc("DELETE /api/ssh-hosts/{id}", hub.deleteSSHHost)
	api.HandleFunc("POST /api/ssh-hosts/{id}/connect", hub.connectSSHHost)
	api.HandleFunc("POST /api/ssh-hosts/{id}/disconnect", hub.disconnectSSHHost)
	api.HandleFunc("POST /api/ssh-hosts/{id}/redeploy", hub.redeploySSHHost)
}

func (hub *Hub) listSSHHosts(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Hosts    []sshhost.HostView `json:"hosts"`
		Settings sshhost.Settings   `json:"settings"`
	}{hub.sshHosts.List(), hub.sshHosts.Settings()})
}

func (hub *Hub) getSSHHostSettings(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, hub.sshHosts.Settings())
}

func (hub *Hub) updateSSHHostSettings(w http.ResponseWriter, r *http.Request) {
	var request struct {
		DefaultBinaryMirrorURL *string `json:"default_binary_mirror_url"`
	}
	if err := readJSON(w, r, &request); err != nil || request.DefaultBinaryMirrorURL == nil {
		writeError(w, http.StatusBadRequest, "default_binary_mirror_url is required")
		return
	}
	settings, err := hub.sshHosts.UpdateSettings(*request.DefaultBinaryMirrorURL)
	if err != nil {
		writeSSHHostError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (hub *Hub) listSSHConfig(w http.ResponseWriter, _ *http.Request) {
	entries, err := hub.sshHosts.ListSSHConfig()
	if err != nil {
		writeSSHHostError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (hub *Hub) testSSHHost(w http.ResponseWriter, r *http.Request) {
	var request sshhost.TestRequest
	if err := readJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid SSH test request")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, hub.sshHosts.Test(r.Context(), request))
}

func (hub *Hub) mutateSSHHost(w http.ResponseWriter, r *http.Request) {
	var request sshhost.HostMutationRequest
	if err := readJSON(w, r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "invalid SSH host request")
		return
	}
	var host sshhost.HostView
	var err error
	status := http.StatusOK
	if r.Method == http.MethodPost {
		status = http.StatusCreated
		host, err = hub.sshHosts.Create(r.Context(), request)
	} else {
		host, err = hub.sshHosts.Update(r.Context(), r.PathValue("id"), request)
	}
	if err != nil {
		writeSSHHostError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, host)
}

func (hub *Hub) deleteSSHHost(w http.ResponseWriter, r *http.Request) {
	var cleanup bool
	if value := r.URL.Query().Get("cleanup_remote"); value != "" {
		var err error
		cleanup, err = strconv.ParseBool(value)
		if err != nil {
			writeError(w, http.StatusBadRequest, "cleanup_remote must be a boolean")
			return
		}
	}
	writeSSHHostAction(w, hub.sshHosts.Delete(r.Context(), r.PathValue("id"), cleanup), http.StatusNoContent)
}

func (hub *Hub) connectSSHHost(w http.ResponseWriter, r *http.Request) {
	writeSSHHostAction(w, hub.sshHosts.Connect(r.PathValue("id")), http.StatusAccepted)
}

func (hub *Hub) disconnectSSHHost(w http.ResponseWriter, r *http.Request) {
	writeSSHHostAction(w, hub.sshHosts.Disconnect(r.Context(), r.PathValue("id")), http.StatusNoContent)
}

func (hub *Hub) redeploySSHHost(w http.ResponseWriter, r *http.Request) {
	writeSSHHostAction(w, hub.sshHosts.Redeploy(r.Context(), r.PathValue("id")), http.StatusAccepted)
}

func writeSSHHostAction(w http.ResponseWriter, err error, status int) {
	if err != nil {
		writeSSHHostError(w, err)
		return
	}
	w.WriteHeader(status)
}

func writeSSHHostError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sshhost.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, sshhost.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, sshhost.ErrReadOnly), errors.Is(err, sshhost.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, sshhost.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "SSH host operation failed")
	}
}
