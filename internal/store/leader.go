package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The leader lease lives outside the numbered schema steps. It only exists on
// PostgreSQL installs that run more than one instance, and creating it on
// demand keeps it out of the way of schema changes.
const leaderTable = `create table if not exists uppies_leader (
	id integer primary key check (id = 1),
	holder text not null,
	expires_at timestamptz not null,
	config_version bigint not null default 0
)`

// PrepareLeader creates the leader lease if it does not exist yet. Only
// PostgreSQL supports it.
func (s *Store) PrepareLeader(ctx context.Context) error {
	if s.Backend() != Postgres {
		return errors.New("running more than one instance requires the postgres backend")
	}
	// The write lock keeps two instances that start together from both creating the table.
	return s.write(ctx, func(tx *transaction) error {
		if _, err := tx.ExecContext(ctx, leaderTable); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			insert into uppies_leader (id, holder, expires_at) values (1, '', now()) on conflict (id) do nothing`)
		return err
	})
}

// ClaimLeader takes or renews the lease for holder when it is free, expired or
// already held by holder. Expiry is judged by the database clock, so the
// instances' own clocks do not matter. It returns whether holder now leads,
// and the config version, which changes whenever monitors were edited.
func (s *Store) ClaimLeader(ctx context.Context, holder string, ttl time.Duration) (held bool, version int64, err error) {
	err = s.db.QueryRowContext(ctx, `
		update uppies_leader set holder = ?, expires_at = now() + cast(? as integer) * interval '1 millisecond'
		where id = 1 and (holder = ? or expires_at < now())
		returning config_version`,
		holder, ttl.Milliseconds(), holder).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	return err == nil, version, err
}

// ReleaseLeader ends holder's lease at once, so that another instance can
// take over without waiting for it to expire.
func (s *Store) ReleaseLeader(ctx context.Context, holder string) error {
	_, err := s.db.ExecContext(ctx, "update uppies_leader set expires_at = now() where id = 1 and holder = ?", holder)
	return err
}

// BumpConfigVersion tells the leading instance that monitors were edited.
func (s *Store) BumpConfigVersion(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "update uppies_leader set config_version = config_version + 1 where id = 1")
	return err
}

// FenceChecks makes RecordCheck commit only while holder holds an unexpired
// lease. An instance that lost the lease, for example while it was frozen,
// then cannot record a check or alert on it. Call it before checks start.
func (s *Store) FenceChecks(holder string) {
	s.fence = holder
}

// checkFence fails with ErrNotLeader when checks are fenced and the lease is
// not held. The share lock makes a takeover wait until this write is done.
// The current time, not the transaction's start, decides whether it expired.
func (s *Store) checkFence(ctx context.Context, tx *transaction) error {
	if s.fence == "" {
		return nil
	}
	var held int
	err := tx.QueryRowContext(ctx,
		"select 1 from uppies_leader where id = 1 and holder = ? and expires_at > clock_timestamp() for share", s.fence).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotLeader
	}
	return err
}
