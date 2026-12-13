package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// ImportConfig uses source IDs until the destination allocates its own.
type ImportConfig struct {
	Monitors    []Monitor
	Channels    []AlertChannel
	Assignments map[int64][]int64
	Pages       []ImportPage
}

type ImportPage struct {
	Project
	Categories []string
	Placements []Placement
}

// Import writes a configuration once. Existing accounts and instance settings stay intact.
func (s *Store) Import(ctx context.Context, data ImportConfig, now int64) error {
	return s.write(ctx, func(tx *transaction) error {
		var occupied bool
		if err := tx.QueryRowContext(ctx, "select exists(select 1 from monitors) or exists(select 1 from projects) or exists(select 1 from alert_channels)").Scan(&occupied); err != nil {
			return err
		}
		if occupied {
			return errors.New("destination already has monitors, pages or channels")
		}
		ids := make(map[int64]int64)
		for _, m := range data.Monitors {
			old := m.ID
			if old <= 0 || ids[old] != 0 {
				return errors.New("invalid or duplicate monitor ID")
			}
			m.MemberIDs = nil
			if err := insertMonitor(ctx, tx, &m, now); err != nil {
				return fmt.Errorf("monitor %d: insert failed", old)
			}
			ids[old] = m.ID
		}
		for _, m := range data.Monitors {
			if len(m.MemberIDs) == 0 {
				continue
			}
			m.ID = ids[m.ID]
			m.MemberIDs = slices.Clone(m.MemberIDs)
			for i, id := range m.MemberIDs {
				m.MemberIDs[i] = ids[id]
			}
			if err := setGroupMembers(ctx, tx, m); err != nil {
				return err
			}
		}
		channels := make(map[int64]int64)
		for _, c := range data.Channels {
			if c.ID <= 0 || channels[c.ID] != 0 {
				return errors.New("invalid or duplicate notification ID")
			}
			id, err := insertAlertChannel(ctx, tx.queries, c, now)
			if err != nil {
				return fmt.Errorf("notification %d: insert failed", c.ID)
			}
			channels[c.ID] = id
		}
		for monitor, list := range data.Assignments {
			for _, channel := range list {
				if ids[monitor] == 0 || channels[channel] == 0 {
					return errors.New("invalid notification assignment")
				}
				if _, err := tx.ExecContext(ctx, "insert into monitor_channels (monitor_id,channel_id) values (?,?)", ids[monitor], channels[channel]); err != nil {
					return err
				}
			}
		}
		for i, p := range data.Pages {
			var id int64
			err := tx.QueryRowContext(ctx, `insert into projects (slug,name,created_at_ms,position,description,theme,footer_text,show_powered_by,noindex)
 values (?,?,?,?,?,?,?,?,?) returning id`, p.Slug, p.Name, now, i+1, p.Description, p.Theme, p.FooterText, p.ShowPoweredBy, p.NoIndex).Scan(&id)
			if err != nil {
				return fmt.Errorf("page %d: insert failed", p.ID)
			}
			placements := slices.Clone(p.Placements)
			for j, place := range placements {
				if ids[place.MonitorID] == 0 {
					return ErrUnknownMonitor
				}
				placements[j].MonitorID = ids[place.MonitorID]
			}
			if err := insertLayout(ctx, tx, id, p.Categories, placements); err != nil {
				return err
			}
		}
		return nil
	})
}
