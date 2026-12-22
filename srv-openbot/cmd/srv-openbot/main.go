// Command srv-openbot gives OpenBot threads their own srv microVMs. `serve`
// is the daemon; the other commands talk to it over its Unix socket.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
	"github.com/Agentifiers/srv-ops/srv-openbot/internal/manager"
)

const usage = `usage: srv-openbot COMMAND [-config FILE]

  serve       run the daemon
  status      list sandboxes
  stop ID     stop a sandbox now, whatever its leases; the disk is kept
  delete ID   delete a sandbox and its disk now, whatever its leases

The default FILE is ~/.config/srv-openbot/config.toml.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, errUsage) {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(64)
		}
		fmt.Fprintf(os.Stderr, "srv-openbot: %v\n", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("usage")

func run(args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	command := args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	config := flags.String("config", "", "")
	if err := flags.Parse(args[1:]); err != nil {
		return errUsage
	}
	operands := map[string]int{"serve": 0, "status": 0, "stop": 1, "delete": 1}
	if n, ok := operands[command]; !ok || flags.NArg() != n {
		return errUsage
	}
	if *config == "" {
		path, err := manager.DefaultConfigPath()
		if err != nil {
			return err
		}
		*config = path
	}
	cfg, err := manager.LoadConfig(*config)
	if err != nil {
		return err
	}
	id := url.PathEscape(flags.Arg(0))
	switch command {
	case "serve":
		return serve(cfg)
	case "status":
		return status(cfg)
	case "stop":
		return call(cfg, http.MethodPost, "/v1/sandboxes/"+id+"/stop", nil)
	default:
		return call(cfg, http.MethodDelete, "/v1/sandboxes/"+id, nil)
	}
}

func serve(cfg *manager.Config) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	m, err := manager.New(cfg, srv.ExecRunner, manager.ExecPipe, log)
	if err != nil {
		return err
	}
	defer m.Close()
	l, err := manager.Listen(cfg.Socket)
	if err != nil {
		return err
	}
	defer os.Remove(cfg.Socket)
	return m.Serve(ctx, l)
}

func call(cfg *manager.Config, method, path string, result any) error {
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", cfg.Socket)
		},
	}}
	req, err := http.NewRequest(method, "http://srv-openbot"+path, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("is the daemon running? %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var body manager.ErrorBody
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Error == "" {
			return errors.New(resp.Status)
		}
		return errors.New(body.Error)
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

func status(cfg *manager.Config) error {
	var list manager.Sandboxes
	if err := call(cfg, http.MethodGet, "/v1/sandboxes", &list); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tHOST\tSTATE\tAGENT\tTHREAD\tLAST ACTIVE\tDELETE AFTER")
	for _, s := range list.Sandboxes {
		agent, thread, deleteAfter := s.AgentID, s.ThreadID, "-"
		switch {
		case agent == "":
			agent, thread = "(spare)", "-"
		case thread == "":
			thread = "(shared)"
		}
		if s.DeleteAfter != nil {
			deleteAfter = s.DeleteAfter.Local().Format(time.DateTime)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Host, s.State, agent, thread, s.LastActiveAt.Local().Format(time.DateTime), deleteAfter)
	}
	return w.Flush()
}
