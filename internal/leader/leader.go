// Package leader lets several Uppies instances share one database while only
// one of them at a time runs the checks and sends the alerts.
package leader

import (
	"context"
	"log/slog"
	"time"
)

const (
	// ttl is how long a claim lasts without renewal. Another instance takes
	// over at most this long, plus one renewal, after the leader goes silent.
	ttl        = 30 * time.Second
	renewEvery = 10 * time.Second
	// claimTimeout bounds one renewal, so that a hung one cannot hold off the fence for long.
	claimTimeout = 5 * time.Second
	// fenceMargin stops the work this long before the lease could expire, so
	// two instances never work at once while their clocks run at the same rate.
	fenceMargin = 10 * time.Second
	releaseWait = 5 * time.Second
	// reloadEvery reloads the leader's monitors even when no edit was
	// signalled, in case an instance saved an edit but could not signal it.
	reloadEvery = 15 * time.Minute
)

// Lease is the shared record of which instance leads.
type Lease interface {
	ClaimLeader(ctx context.Context, holder string, ttl time.Duration) (held bool, version int64, err error)
	ReleaseLeader(ctx context.Context, holder string) error
}

// Leader runs Work while this instance holds the lease.
type Leader struct {
	lease  Lease
	holder string
	work   func(context.Context) error
	// changed is called when the config version moves, which means monitors were edited on some instance.
	changed func()
	log     *slog.Logger

	ttl, renewEvery, claimTimeout, fenceMargin, reloadEvery time.Duration
}

// New returns a leader that claims lease as holder, which must be unique
// among the instances. work runs until its context ends; changed is called
// when another instance edits monitors.
func New(lease Lease, holder string, work func(context.Context) error, changed func(), log *slog.Logger) *Leader {
	return &Leader{
		lease: lease, holder: holder, work: work, changed: changed, log: log,
		ttl: ttl, renewEvery: renewEvery, claimTimeout: claimTimeout, fenceMargin: fenceMargin, reloadEvery: reloadEvery,
	}
}

// running is the work while this instance leads. The zero value is not running.
type running struct {
	cancel context.CancelFunc
	done   chan error
	// fenceAt is when the work must stop unless the lease is renewed first.
	fenceAt time.Time
	version int64
}

func (r *running) active() bool { return r.cancel != nil }

// fence fires when the work must stop. It never fires while nothing runs.
func (r *running) fence() <-chan time.Time {
	if !r.active() {
		return nil
	}
	return time.After(time.Until(r.fenceAt))
}

// Run claims and renews the lease until ctx ends, and runs the work while it
// is held. On return the work has stopped and the lease is released.
func (l *Leader) Run(ctx context.Context) {
	renewals := time.NewTicker(l.renewEvery)
	defer renewals.Stop()
	reloads := time.NewTicker(l.reloadEvery)
	defer reloads.Stop()
	var r running
	// sitOut skips one renewal after this instance gave up the lease, so
	// that another instance gets the chance to claim it.
	sitOut := false
	l.renew(ctx, &r)
	for {
		select {
		case <-ctx.Done():
			l.resign(&r)
			return
		case <-renewals.C:
			if !sitOut {
				l.renew(ctx, &r)
			}
			sitOut = false
		case <-reloads.C:
			if r.active() {
				l.changed()
			}
		case <-r.fence():
			l.log.Warn("the leader lease was not renewed in time, so this instance stops checking", "instance", l.holder)
			l.stop(&r)
		case err := <-r.done:
			// The work stopped by itself, most likely on a database error.
			// Another instance may do better, so this one gives up the lease
			// and sits out a renewal before it claims it again.
			l.log.Error("checks stopped, so this instance gives up the leader lease", "error", err)
			r.cancel()
			r = running{}
			l.release()
			sitOut = true
		}
	}
}

func (l *Leader) renew(ctx context.Context, r *running) {
	started := time.Now()
	claimCtx, cancel := context.WithTimeout(ctx, l.claimTimeout)
	held, version, err := l.lease.ClaimLeader(claimCtx, l.holder, l.ttl)
	cancel()
	switch {
	case err != nil:
		// A short database outage should not hand over. The fence stops the work if it lasts.
		if ctx.Err() == nil {
			l.log.Warn("renew the leader lease", "error", err)
		}
	case !held:
		l.stop(r)
	case !r.active():
		l.start(ctx, r, version)
	case version != r.version:
		r.version = version
		l.changed()
	}
	if held {
		r.fenceAt = started.Add(l.ttl - l.fenceMargin)
	}
}

func (l *Leader) start(ctx context.Context, r *running, version int64) {
	workCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- l.work(workCtx) }()
	*r = running{cancel: cancel, done: done, version: version}
	l.log.Info("this instance now runs the checks", "instance", l.holder)
}

// stop ends the work and waits for it.
func (l *Leader) stop(r *running) {
	if !r.active() {
		return
	}
	r.cancel()
	if err := <-r.done; err != nil {
		l.log.Error("checks stopped", "error", err)
	}
	*r = running{}
	l.log.Info("this instance no longer runs the checks", "instance", l.holder)
}

// resign stops the work and frees the lease, so another instance takes over
// at its next renewal instead of waiting for the lease to expire.
func (l *Leader) resign(r *running) {
	if !r.active() {
		return
	}
	l.stop(r)
	l.release()
}

func (l *Leader) release() {
	ctx, cancel := context.WithTimeout(context.Background(), releaseWait)
	defer cancel()
	if err := l.lease.ReleaseLeader(ctx, l.holder); err != nil {
		l.log.Warn("release the leader lease", "error", err)
	}
}
