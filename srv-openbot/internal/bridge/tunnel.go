package bridge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
	"github.com/Agentifiers/srv-ops/srv-openbot/internal/manager"
)

const (
	openTimeout = 30 * time.Second
	heartbeat   = 10 * time.Second
	// closeWait covers the guard's own time to end omp.
	closeWait = 10 * time.Second
)

// guest is the connection to a VM.
type guest interface {
	run(ctx context.Context, command string, stdin io.Reader) ([]byte, error)
	// forward makes the Unix socket on this host reachable in the VM on the
	// returned loopback port.
	forward(ctx context.Context, socket string) (port int, err error)
	start(command string) (*process, error)
	// done is closed when the connection is lost.
	done() <-chan struct{}
	close()
}

// process is a command that runs in the VM.
type process struct {
	in   io.WriteCloser
	out  io.Reader
	wait func() error
}

// runDir holds a bridge's files in the VM, on tmpfs. It exists as long as the
// bridge's guard runs.
func runDir(id string) string { return "/run/srv-openbot/" + id }

func script(text string, args ...string) string {
	command := "bash -c " + srv.ShellQuote(text) + " srv-openbot"
	for _, a := range args {
		command += " " + srv.ShellQuote(a)
	}
	return command
}

const (
	// guardScript ID RUNDIR ends the bridge's omp processes when the bridge
	// is gone: when its heartbeats on stdin end, or stop for 45 seconds
	// because this host sleeps or lost its network. It runs in a session of
	// its own, which outlives the ssh connection. It finds omp by a variable
	// in its environment, so it also ends the helpers omp starts, but no
	// server an agent left running.
	guardScript = `run=$2
omps() {
	for p in /proc/[0-9]*; do
		case $(readlink "$p/exe" 2>/dev/null) in
		` + manager.OMPDir + `/omp-*) ;;
		*) continue ;;
		esac
		if tr '\0' '\n' 2>/dev/null <"$p/environ" | grep -qx "SRV_OPENBOT_BRIDGE=$1"; then echo "${p#/proc/}"; fi
	done
}
trap '' HUP TERM INT PIPE
umask 077
mkdir -p "$run" || exit 1
echo ready
while IFS= read -r -t 45 _; do :; done
rm -rf "$run"
quiet=0 asked=
for i in $(seq 200); do
	pids=$(omps "$1")
	if [ -z "$pids" ]; then
		quiet=$((quiet + 1))
		[ "$quiet" -lt 5 ] || exit 0
	else
		quiet=0
		if [ -z "$asked" ]; then asked=$i; kill -TERM $pids 2>/dev/null
		elif [ $((i - asked)) -gt 20 ]; then kill -KILL $pids 2>/dev/null
		fi
	fi
	sleep 0.1
done
`
	// launchScript ID RUNDIR ARGS... runs omp with the bridge's models.yml and
	// services.md, if there is one, and the VM's own environment;
	// SRV_OPENBOT_BRIDGE and the services' variables are all that is added to
	// it. The files are mounted for this omp only, because another bridge to
	// the same VM has other ports. The mount fails once the guard is gone.
	launchScript = `set -eu
id=$1 models=$2/models.yml services=$2/services.md agent=/root/.omp/agent
shift 2
mkdir -p "$agent"
[ -e "$agent/models.yml" ] || : >"$agent/models.yml"
mount --bind "$models" "$agent/models.yml"
if [ -e "$services" ]; then
	[ -e "$agent/APPEND_SYSTEM.md" ] || : >"$agent/APPEND_SYSTEM.md"
	cat "$agent/APPEND_SYSTEM.md" >>"$services"
	mount --bind "$services" "$agent/APPEND_SYSTEM.md"
fi
cd ` + manager.Workspace + `
export SRV_OPENBOT_BRIDGE=$id
exec ` + manager.OMPPath + ` "$@"
`
)

func ompCommand(id string, env, args []string) string {
	command := "exec env "
	for _, v := range env {
		command += srv.ShellQuote(v) + " "
	}
	return command + "unshare --mount --propagation slave " + script(launchScript, append([]string{id, runDir(id)}, args...)...)
}

// tunnel is a guest over one ssh connection that all commands share.
type tunnel struct {
	vm, control string
	stderr      io.Writer
	master      *exec.Cmd
	beats       io.WriteCloser
	ended       chan struct{}
}

// hostEnv is all of the bridge's environment that ssh gets. The rest is
// OpenBot's, with secrets, and an ssh config can send any of it to the VM.
var hostEnv = []string{"HOME", "PATH", "USER", "LOGNAME", "SHELL", "TMPDIR", "SSH_AUTH_SOCK"}

func sshCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Env = []string{}
	for _, name := range hostEnv {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	return cmd
}

func openTunnel(ctx context.Context, vm, id, dir string, stderr io.Writer) (guest, error) {
	t := &tunnel{vm: vm, control: filepath.Join(dir, "ssh"), stderr: stderr, ended: make(chan struct{})}
	guard := "setsid -f -w " + script(guardScript, id, runDir(id))
	t.master = sshCommand(context.Background(), append([]string{"-M", "-S", t.control, "-o", "ControlPersist=no"}, manager.GuestArgs(vm, guard)...)...)
	var diagnostics tail
	t.master.Stderr = &diagnostics
	var err error
	if t.beats, err = t.master.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := t.master.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := t.master.Start(); err != nil {
		return nil, err
	}
	ready := make(chan struct{})
	go func() {
		r := bufio.NewReader(out)
		if line, _ := r.ReadString('\n'); line == "ready\n" {
			close(ready)
		}
		io.Copy(io.Discard, r)
		t.master.Wait()
		close(t.ended)
	}()
	select {
	case <-ready:
		go t.beat()
		return t, nil
	case <-t.ended:
		err = fmt.Errorf("ssh failed: %s", diagnostics.String())
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(openTimeout):
		err = fmt.Errorf("no ssh connection after %s: %s", openTimeout, diagnostics.String())
	}
	t.close()
	return nil, err
}

func (t *tunnel) beat() {
	for {
		if _, err := io.WriteString(t.beats, "\n"); err != nil {
			return
		}
		select {
		case <-t.ended:
			return
		case <-time.After(heartbeat):
		}
	}
}

func (t *tunnel) done() <-chan struct{} { return t.ended }

func (t *tunnel) close() {
	t.beats.Close()
	select {
	case <-t.ended:
	case <-time.After(closeWait):
		t.master.Process.Kill()
	}
}

// command runs over the shared connection or not at all: without the false
// proxy, ssh would open a second one that no guard watches.
func (t *tunnel) command(ctx context.Context, command string) *exec.Cmd {
	return sshCommand(ctx, append([]string{"-S", t.control, "-o", "ControlMaster=no", "-o", "ProxyCommand=false"}, manager.GuestArgs(t.vm, command)...)...)
}

func (t *tunnel) run(ctx context.Context, command string, stdin io.Reader) ([]byte, error) {
	var stdout bytes.Buffer
	var stderr tail
	cmd := t.command(ctx, command)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &stdout, &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, stderr.String())
	}
	return stdout.Bytes(), nil
}

func (t *tunnel) forward(ctx context.Context, socket string) (int, error) {
	cmd := sshCommand(ctx, "-S", t.control, "-O", "forward", "-R", "127.0.0.1:0:"+socket, "root@"+t.vm)
	var stderr tail
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return 0, fmt.Errorf("forwarding a port from the VM: %w: %s", err, stderr.String())
	}
	port, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 16)
	if err != nil || port == 0 {
		return 0, errors.New("forwarding a port from the VM: ssh named no port")
	}
	return int(port), nil
}

func (t *tunnel) start(command string) (*process, error) {
	cmd := t.command(context.Background(), command)
	cmd.Stderr = t.stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &process{in: in, out: out, wait: cmd.Wait}, nil
}

// tail keeps the end of a command's stderr.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	t.buf = t.buf[max(0, len(t.buf)-2000):]
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(bytes.TrimSpace(t.buf)), "")
}
