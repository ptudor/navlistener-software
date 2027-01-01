package server

import (
	"encoding/json"
	"net/http"
)

// Process identifies an execution in local diagnostics. Only InstanceID is
// used for authorization, durable receipts and the operator audience.
type Process struct {
	InstanceID string `json:"instance_id"`
	NodeID     string `json:"node_id"`
	ProcessID  string `json:"process_id"`
}

type Phase string

const (
	Starting  Phase = "starting"
	Standby   Phase = "standby"
	Accepting Phase = "accepting"
	Draining  Phase = "draining"
)

func (s *Server) SetProcess(p Process) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.process = p
}

func (s *Server) SetPhase(phase Phase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phase = phase
}

// Accepting gates new work. Existing streams keep their deadlines and
// authorization checks throughout a pre-drain until normal shutdown.
func (s *Server) Accepting() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.phase == Accepting && s.failure == ""
}

// SetRoutes keeps a disabled listener out of its load balancer.
func (s *Server) SetRoutes(api, push bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apiEnabled, s.pushEnabled = api, push
}

// SetWarm requires the first fresh frame before routing API traffic.
// This is independent of the startup grace period on the liveness probe.
func (s *Server) SetWarm(warm func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.warm = warm
}

// Readiness is a routing decision. A feeder must be able to connect to
// restore freshness, even when every current input has gone quiet.
func (s *Server) Readiness(push bool) (bool, string) {
	status, _, degraded := s.status()
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch {
	case status == "failed" || s.failure != "":
		return false, "failed"
	case s.phase != Accepting:
		return false, string(s.phase)
	case (push && !s.pushEnabled) || (!push && !s.apiEnabled):
		return false, "disabled"
	case status == "degraded" && !(push && len(degraded) == 1 && degraded["ingest"] != ""):
		return false, "degraded"
	case !push && s.warm != nil && !s.warm():
		return false, "warming"
	default:
		return true, string(Accepting)
	}
}

func (s *Server) readiness(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	ready, status := s.Readiness(r.URL.Path == "/readyz/push")
	s.mu.RLock()
	p := s.process
	s.mu.RUnlock()
	if !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(struct {
		Process
		Status string `json:"status"`
		Ready  bool   `json:"ready"`
	}{p, status, ready})
}
