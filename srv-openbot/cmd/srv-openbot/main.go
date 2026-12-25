// Command srv-openbot gives OpenBot threads their own srv microVMs. `serve`
// is the daemon; the other commands talk to it over its Unix socket.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
	"github.com/Agentifiers/srv-ops/srv-openbot/internal/bridge"
	"github.com/Agentifiers/srv-ops/srv-openbot/internal/manager"
)

const usage = `usage: srv-openbot COMMAND [-config FILE]

  serve       run the daemon
  status      list sandboxes
  stop ID     stop a sandbox now, whatever its leases; the disk is kept
  delete ID   delete a sandbox and its disk now, whatever its leases
  vaults      list the agents' 1Password vaults and check that they can be read
  acp -- omp acp
              speak ACP on stdin and stdout with omp in the thread's VM, or
              run the command here if the thread has none; OpenBot runs this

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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if command == "acp" && flags.NArg() > 0 {
		return acp(ctx, *config, flags.Args())
	}
	operands := map[string]int{"serve": 0, "status": 0, "stop": 1, "delete": 1, "vaults": 0}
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
	client := manager.NewClient(cfg.Socket)
	id := url.PathEscape(flags.Arg(0))
	switch command {
	case "serve":
		return serve(ctx, cfg)
	case "status":
		return status(ctx, client)
	case "vaults":
		return bridge.CheckVaults(ctx, cfg, os.Stdout)
	case "stop":
		return client.Call(ctx, http.MethodPost, "/v1/sandboxes/"+id+"/stop", nil, nil)
	default:
		return client.Call(ctx, http.MethodDelete, "/v1/sandboxes/"+id, nil, nil)
	}
}

func serve(ctx context.Context, cfg *manager.Config) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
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

// acp never returns for a thread that runs on this host: the process becomes
// the command.
func acp(ctx context.Context, config string, command []string) error {
	// A client that is gone is a write error to clean up after. Caught, not
	// ignored: the command would inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	return bridge.Run(ctx, bridge.Options{
		Config:  config,
		Command: command,
		Getenv:  os.Getenv,
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
	})
}

func status(ctx context.Context, client *manager.Client) error {
	var list manager.Sandboxes
	if err := client.Call(ctx, http.MethodGet, "/v1/sandboxes", nil, &list); err != nil {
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
