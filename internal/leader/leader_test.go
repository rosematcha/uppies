package leader

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// fakeLease behaves like the database lease. An unreachable holder's claims fail.
type fakeLease struct {
	mu          sync.Mutex
	holder      string
	expiresAt   time.Time
	version     int64
	unreachable map[string]bool
}

var errUnreachable = errors.New("database unreachable")

func (f *fakeLease) ClaimLeader(_ context.Context, holder string, ttl time.Duration) (bool, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable[holder] {
		return false, 0, errUnreachable
	}
	now := time.Now()
	if f.holder != holder && now.Before(f.expiresAt) {
		return false, 0, nil
	}
	f.holder, f.expiresAt = holder, now.Add(ttl)
	return true, f.version, nil
}

func (f *fakeLease) ReleaseLeader(_ context.Context, holder string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.holder == holder {
		f.expiresAt = time.Now()
	}
	return nil
}

func (f *fakeLease) set(change func(*fakeLease)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// instances counts how many instances run checks at once.
type instances struct {
	working, most atomic.Int32
	started       sync.Map // holder -> true once it worked
}

func (in *instances) leader(lease Lease, holder string, changed func()) *Leader {
	work := func(ctx context.Context) error {
		in.started.Store(holder, true)
		now := in.working.Add(1)
		for {
			most := in.most.Load()
			if now <= most || in.most.CompareAndSwap(most, now) {
				break
			}
		}
		<-ctx.Done()
		in.working.Add(-1)
		return nil
	}
	return New(lease, holder, work, changed, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func (in *instances) worked(holder string) bool {
	_, ok := in.started.Load(holder)
	return ok
}

func TestOnlyOneInstanceRunsTheChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &fakeLease{}
		var in instances
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		for _, holder := range []string{"botan", "homepi"} {
			wg.Go(func() { in.leader(lease, holder, func() {}).Run(ctx) })
		}
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if in.working.Load() != 1 || in.most.Load() != 1 {
			t.Fatalf("working = %d, most at once = %d, want 1 and 1", in.working.Load(), in.most.Load())
		}
		cancel()
		wg.Wait()
		if in.working.Load() != 0 {
			t.Fatal("work is still running after shutdown")
		}
	})
}

func TestAnotherInstanceTakesOverWhenTheLeaderGoesDark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &fakeLease{unreachable: map[string]bool{"homepi": true}}
		var in instances
		var wg sync.WaitGroup
		wg.Go(func() { in.leader(lease, "botan", func() {}).Run(t.Context()) })
		synctest.Wait()
		lease.set(func(f *fakeLease) { f.unreachable["homepi"] = false })
		wg.Go(func() { in.leader(lease, "homepi", func() {}).Run(t.Context()) })
		time.Sleep(time.Minute)
		synctest.Wait()
		if !in.worked("botan") || in.worked("homepi") {
			t.Fatal("botan should lead while it renews")
		}

		// Botan loses its connection, as when its site loses power or internet.
		lease.set(func(f *fakeLease) { f.unreachable["botan"] = true })
		time.Sleep(ttl + renewEvery)
		synctest.Wait()
		if !in.worked("homepi") {
			t.Fatalf("homepi did not take over within %s", ttl+renewEvery)
		}
		if in.most.Load() != 1 {
			t.Fatalf("%d instances ran checks at once", in.most.Load())
		}
	})
}

func TestShutdownHandsOverAtTheNextRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &fakeLease{}
		var in instances
		botan, stopBotan := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(func() { in.leader(lease, "botan", func() {}).Run(botan) })
		synctest.Wait()
		wg.Go(func() { in.leader(lease, "homepi", func() {}).Run(t.Context()) })
		synctest.Wait()

		stopBotan()
		time.Sleep(renewEvery)
		synctest.Wait()
		if !in.worked("homepi") {
			t.Fatalf("homepi did not take over within one renewal (%s)", renewEvery)
		}
	})
}

func TestEditsElsewhereReloadTheLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &fakeLease{}
		var in instances
		var reloads atomic.Int32
		go in.leader(lease, "botan", func() { reloads.Add(1) }).Run(t.Context())
		time.Sleep(time.Minute)
		synctest.Wait()
		if reloads.Load() != 0 {
			t.Fatalf("reloaded %d times without an edit", reloads.Load())
		}
		lease.set(func(f *fakeLease) { f.version++ })
		time.Sleep(renewEvery)
		synctest.Wait()
		if reloads.Load() != 1 {
			t.Fatalf("reloaded %d times after one edit, want 1", reloads.Load())
		}
	})
}

func TestFailingChecksGiveUpTheLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &fakeLease{}
		var starts atomic.Int32
		failing := func(context.Context) error {
			starts.Add(1)
			return errUnreachable
		}
		quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
		go New(lease, "botan", failing, func() {}, quiet).Run(t.Context())
		synctest.Wait()
		var in instances
		go in.leader(lease, "homepi", func() {}).Run(t.Context())
		time.Sleep(time.Minute)
		synctest.Wait()
		if !in.worked("homepi") {
			t.Fatal("homepi did not take over from an instance whose checks keep failing")
		}
		if n := starts.Load(); n > 2 {
			t.Fatalf("botan started failing checks %d times in a minute, want no tight loop", n)
		}
	})
}

func TestTheLeaderReloadsNowAndThen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var in instances
		var reloads atomic.Int32
		go in.leader(&fakeLease{}, "botan", func() { reloads.Add(1) }).Run(t.Context())
		time.Sleep(reloadEvery + time.Second)
		synctest.Wait()
		if reloads.Load() != 1 {
			t.Fatalf("reloaded %d times in %s, want 1", reloads.Load(), reloadEvery)
		}
	})
}

func TestAFailingInstanceLetsAHealthyOneLead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := &fakeLease{}
		failing := func(ctx context.Context) error {
			select {
			case <-time.After(500 * time.Millisecond): // fails while loading monitors
				return errUnreachable
			case <-ctx.Done():
				return nil
			}
		}
		quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
		go New(lease, "botan", failing, func() {}, quiet).Run(t.Context())
		time.Sleep(100 * time.Millisecond) // homepi polls just after botan
		var in instances
		go in.leader(lease, "homepi", func() {}).Run(t.Context())
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if !in.worked("homepi") {
			t.Fatal("the healthy instance never got the lease")
		}
	})
}
