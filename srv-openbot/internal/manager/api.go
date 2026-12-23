package manager

import (
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"
)

const (
	maxBody     = 16 << 20
	maxLeaseTTL = 24 * 60 * 60 // seconds
)

var leaseIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// ListedView is a sandbox in the list, with who uses it. A VM shared by an
// agent's threads has an empty threadId; a spare VM has no owner at all.
type ListedView struct {
	View
	ServerID     string     `json:"serverId"`
	AgentID      string     `json:"agentId"`
	ThreadID     string     `json:"threadId"`
	LastActiveAt time.Time  `json:"lastActiveAt"`
	DeleteAfter  *time.Time `json:"deleteAfter,omitempty"`
}

// Sandboxes is the body of GET /v1/sandboxes.
type Sandboxes struct {
	Sandboxes []ListedView `json:"sandboxes"`
}

// EnsureRequest is the body of POST /v1/sandboxes/ensure.
type EnsureRequest struct {
	ServerID string `json:"serverId"`
	AgentID  string `json:"agentId"`
	ThreadID string `json:"threadId"`
	Main     *bool  `json:"main"`
}

// Ensured answers an EnsureRequest. Mode is "local", or "vm" with a sandbox.
type Ensured struct {
	Mode    string `json:"mode"`
	Sandbox *View  `json:"sandbox,omitempty"`
}

// LeaseRequest is the body of PUT /v1/sandboxes/{id}/leases/{leaseId}.
type LeaseRequest struct {
	TTLSeconds int64 `json:"ttlSeconds"`
}

// ErrorBody is the body of every error response.
type ErrorBody struct {
	Error string `json:"error"`
}

// Handler serves the HTTP API.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, f func(*http.Request) (int, any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			status, body, err := f(r)
			if err != nil {
				status, body = http.StatusInternalServerError, ErrorBody{err.Error()}
				var ae *apiError
				if errors.As(err, &ae) {
					status = ae.status
				}
			}
			if body == nil {
				w.WriteHeader(status)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(body)
		})
	}
	handle("GET /healthz", func(*http.Request) (int, any, error) {
		return http.StatusOK, map[string]bool{"ok": true}, nil
	})
	handle("POST /v1/sandboxes/ensure", m.handleEnsure)
	handle("GET /v1/sandboxes", m.handleList)
	handle("PUT /v1/sandboxes/{id}/leases/{leaseId}", m.handleLease)
	handle("DELETE /v1/sandboxes/{id}/leases/{leaseId}", func(r *http.Request) (int, any, error) {
		id := r.PathValue("leaseId")
		if !leaseIDRE.MatchString(id) {
			return 0, nil, errLeaseID
		}
		return http.StatusNoContent, nil, m.unlease(r.PathValue("id"), id)
	})
	handle("POST /v1/sandboxes/{id}/stop", func(r *http.Request) (int, any, error) {
		v, err := m.stopID(r.Context(), r.PathValue("id"))
		return http.StatusOK, v, err
	})
	handle("POST /v1/sandboxes/{id}/resume", func(r *http.Request) (int, any, error) {
		v, err := m.resumeID(r.Context(), r.PathValue("id"))
		return http.StatusOK, v, err
	})
	handle("DELETE /v1/sandboxes/{id}", func(r *http.Request) (int, any, error) {
		return http.StatusNoContent, nil, m.deleteID(r.Context(), r.PathValue("id"))
	})
	handle("PUT /v1/servers/{serverId}/threads", m.handleThreads)
	handle("/", func(r *http.Request) (int, any, error) {
		return 0, nil, apiErrorf(http.StatusNotFound, "no route %s %s", r.Method, r.URL.Path)
	})
	return mux
}

var errLeaseID = apiErrorf(http.StatusBadRequest, "leaseId must match %s", leaseIDRE)

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return apiErrorf(http.StatusBadRequest, "invalid request body: %v", err)
	}
	return nil
}

func (m *Manager) handleEnsure(r *http.Request) (int, any, error) {
	var req EnsureRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	if req.ServerID == "" || req.AgentID == "" || req.ThreadID == "" || req.Main == nil {
		return 0, nil, apiErrorf(http.StatusBadRequest, "serverId, agentId, threadId and main are required")
	}
	o, ok := m.cfg.agent(req.AgentID).owner(req.ServerID, req.AgentID, req.ThreadID, *req.Main)
	if !ok {
		return http.StatusOK, Ensured{Mode: "local"}, nil
	}
	v, err := m.ensure(r.Context(), o)
	return http.StatusOK, Ensured{Mode: "vm", Sandbox: &v}, err
}

func (m *Manager) handleLease(r *http.Request) (int, any, error) {
	var req LeaseRequest
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	leaseID := r.PathValue("leaseId")
	switch {
	case !leaseIDRE.MatchString(leaseID):
		return 0, nil, errLeaseID
	case req.TTLSeconds < 1 || req.TTLSeconds > maxLeaseTTL:
		return 0, nil, apiErrorf(http.StatusBadRequest, "ttlSeconds must be between 1 and %d", maxLeaseTTL)
	}
	expiry, err := m.lease(r.Context(), r.PathValue("id"), leaseID, time.Duration(req.TTLSeconds)*time.Second)
	return http.StatusOK, map[string]time.Time{"expiresAt": expiry}, err
}

func (m *Manager) handleList(*http.Request) (int, any, error) {
	resp := Sandboxes{Sandboxes: []ListedView{}}
	for _, sb := range m.all() {
		rec := m.record(sb)
		resp.Sandboxes = append(resp.Sandboxes, ListedView{
			View:         rec.view(),
			ServerID:     rec.ServerID,
			AgentID:      rec.AgentID,
			ThreadID:     rec.ThreadID,
			LastActiveAt: rec.LastActiveAt,
			DeleteAfter:  rec.DeleteAfter,
		})
	}
	slices.SortFunc(resp.Sandboxes, func(a, b ListedView) int { return cmp.Compare(a.ID, b.ID) })
	return http.StatusOK, resp, nil
}

func (m *Manager) handleThreads(r *http.Request) (int, any, error) {
	var req struct {
		Threads *[]Thread `json:"threads"`
	}
	if err := decode(r, &req); err != nil {
		return 0, nil, err
	}
	// A body without a list must not read as "every thread is gone".
	if req.Threads == nil {
		return 0, nil, apiErrorf(http.StatusBadRequest, "threads is required")
	}
	seen := make(map[string]bool, len(*req.Threads))
	for _, t := range *req.Threads {
		switch {
		case t.AgentID == "" || t.ThreadID == "":
			return 0, nil, apiErrorf(http.StatusBadRequest, "every thread needs agentId and threadId")
		case t.State != "open" && t.State != "archived":
			return 0, nil, apiErrorf(http.StatusBadRequest, "thread %q: state must be open or archived", t.ThreadID)
		case seen[t.ThreadID]:
			return 0, nil, apiErrorf(http.StatusBadRequest, "thread %q is listed twice", t.ThreadID)
		}
		seen[t.ThreadID] = true
	}
	return http.StatusNoContent, nil, m.setThreads(r.PathValue("serverId"), *req.Threads)
}
