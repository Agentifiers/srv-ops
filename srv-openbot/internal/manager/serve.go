package manager

import (
	"context"
	"net"
	"net/http"
	"time"
)

// Serve answers the API on l and runs the loop until ctx is done.
func (m *Manager) Serve(ctx context.Context, l net.Listener) error {
	server := &http.Server{Handler: m.Handler(), ReadHeaderTimeout: 10 * time.Second}
	m.background(m.Run)
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(l) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	m.interrupt() // ends the requests that wait for a VM
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(sctx); err != nil {
		return server.Close()
	}
	return nil
}
