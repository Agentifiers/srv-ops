package srv_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Agentifiers/srv-ops/pkg/srv"
	"github.com/Agentifiers/srv-ops/pkg/srv/srvtest"
)

func TestInspectAndNotFound(t *testing.T) {
	f := srvtest.New()
	f.Instances["gha-1"] = srv.Instance{Name: "gha-1", State: "ready", TailscaleIP: "100.64.0.1"}
	c := srv.NewClient("srv", f.Run, nil)
	inst, err := c.Inspect(context.Background(), "gha-1")
	if err != nil || inst.State != "ready" || inst.TailscaleIP != "100.64.0.1" {
		t.Fatalf("Inspect = %+v, %v", inst, err)
	}
	if _, err := c.Inspect(context.Background(), "gha-2"); !errors.Is(err, srv.ErrNotFound) {
		t.Fatalf("Inspect missing = %v", err)
	}
	if err := c.Delete(context.Background(), "gha-2"); !errors.Is(err, srv.ErrNotFound) {
		t.Fatalf("Delete missing = %v", err)
	}
	// Other failures are not mistaken for not-found.
	other := srv.NewClient("srv", func(context.Context, []byte, string, ...string) ([]byte, error) {
		return nil, srvtest.CommandError(nil, "ssh: connect to host srv port 22: Connection refused")
	}, nil)
	if _, err := other.Inspect(context.Background(), "gha-1"); err == nil || errors.Is(err, srv.ErrNotFound) {
		t.Fatalf("Inspect on ssh failure = %v", err)
	}
}

// Fan-out requests (list, bare names) from any number of concurrent callers
// never exceed the gate's limit at srv-front, and host/name requests are not
// held up behind them.
func TestFanoutBounded(t *testing.T) {
	f := srvtest.New()
	f.Front = true
	f.Instances["gha-1"] = srv.Instance{Name: "gha-1", State: "ready"}
	var mu sync.Mutex
	inFlight, peak := 0, 0
	run := func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		return f.Run(ctx, stdin, name, args...)
	}
	const slots = 2
	gate := srv.Limit(slots)
	c := srv.NewClient("srv", run, gate)

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 12 {
		wg.Go(func() {
			var err error
			if i%2 == 0 {
				_, err = c.List(context.Background())
			} else {
				_, err = c.Inspect(context.Background(), "gha-1")
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if peak > slots {
		t.Fatalf("%d fan-out requests in flight, want at most %d", peak, slots)
	}

	// All slots taken: a bare name waits (and gives up with its context),
	// host/name goes through.
	for range slots {
		release, err := gate(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	if _, err := c.Inspect(context.Background(), srv.Target("gha-1", "a")); err != nil {
		t.Fatalf("Inspect a/gha-1 with slots full = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := c.Delete(ctx, "gha-1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete bare name with slots full = %v, want deadline exceeded", err)
	}
	if f.Called("delete") {
		t.Fatal("bare-name delete reached srv-front while every slot was held")
	}
}

func TestBehindFrontend(t *testing.T) {
	ctx := context.Background()
	f := srvtest.New()
	f.Front = true
	f.Instances["gha-1"] = srv.Instance{Name: "gha-1", State: "ready", TailscaleIP: "100.64.0.1"}
	c := srv.NewClient("srv", f.Run, nil)

	insts, err := c.List(ctx)
	if err != nil || len(insts) != 1 || insts[0].Name != "gha-1" || insts[0].Host != "a" {
		t.Fatalf("List = %+v, %v", insts, err)
	}
	if host, err := c.Locate(ctx, "gha-1"); err != nil || host != "a" {
		t.Fatalf("Locate = %q, %v", host, err)
	}
	if inst, err := c.Inspect(ctx, srv.Target("gha-1", "a")); err != nil || inst.State != "ready" {
		t.Fatalf("Inspect a/gha-1 = %+v, %v", inst, err)
	}
	// Every host answered and none has it: definite absence.
	if _, err := c.Inspect(ctx, "gha-2"); !errors.Is(err, srv.ErrNotFound) {
		t.Fatalf("Inspect missing bare name = %v", err)
	}
	if _, err := c.Inspect(ctx, srv.Target("gha-2", "a")); !errors.Is(err, srv.ErrNotFound) {
		t.Fatalf("Inspect missing a/gha-2 = %v", err)
	}

	// An unreachable host never reads as an empty or smaller inventory, and a
	// bare name that cannot be resolved is not "does not exist".
	f.HostDown = true
	if insts, err := c.List(ctx); err == nil {
		t.Fatalf("List with a host down = %+v, want error", insts)
	}
	if _, err := c.Inspect(ctx, "gha-1"); err == nil || errors.Is(err, srv.ErrNotFound) {
		t.Fatalf("Inspect bare name with a host down = %v, want non-not-found error", err)
	}
	if inst, err := c.Inspect(ctx, srv.Target("gha-1", "a")); err != nil || inst.Name != "gha-1" {
		t.Fatalf("Inspect a/gha-1 with b down = %+v, %v", inst, err)
	}
}
