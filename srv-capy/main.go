// Command srv-capy-dispatch is the dispatch program of a Capy org dock
// (https://docs.capy.ai/docks/custom). It runs every sandbox in its own srv
// microVM and lets srv-front choose the host.
//
// The connector starts it once per operation, with every parameter in the
// environment. It prints one JSON object; exit 2 means the sandbox does not
// exist, exit 3 that the operation is not supported.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Agentifiers/srv-ops/pkg/srv"
	"github.com/Agentifiers/srv-ops/srv-capy/internal/dispatch"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out, err := run(ctx)
	if out != nil {
		if encErr := json.NewEncoder(os.Stdout).Encode(out); encErr != nil && err == nil {
			err = encErr
		}
	}
	switch {
	case err == nil:
	case errors.Is(err, dispatch.ErrAbsent):
		os.Exit(2)
	case errors.Is(err, dispatch.ErrUnsupported):
		os.Exit(3)
	default:
		fmt.Fprintln(os.Stderr, "srv-capy-dispatch:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) (any, error) {
	cfg, err := dispatch.ConfigFromEnv(os.Getenv)
	if err != nil {
		return nil, err
	}
	req := dispatch.RequestFromEnv(os.Getenv)
	d := dispatch.New(cfg, srv.ExecRunner)
	return d.Run(ctx, req)
}
