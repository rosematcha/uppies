package kuma

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"uppies/internal/store"
)

func (b *backup) readSQLite(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", "file:"+url.PathEscape(path)+"?mode=ro&_pragma=trusted_schema(0)")
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := b.readMonitors(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "select id, active, config from notification order by id")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n notification
		if err := rows.Scan(&n.ID, &n.Active, &n.Config); err != nil {
			return errors.New("invalid Kuma notification")
		}
		b.NotificationList = append(b.NotificationList, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return b.readPages(ctx, tx)
}

func (b *backup) readMonitors(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `select m.id,m.name,m.type,m.active,coalesce(m.parent,0),m.interval,m.timeout,m.maxretries,m.retry_interval,
 coalesce(m.url,''),coalesce(m.hostname,''),coalesce(m.port,0),m.method,coalesce(m.keyword,''),m.invert_keyword,
 m.ignore_tls,m.upside_down,m.accepted_statuscodes_json,coalesce(m.headers,''),coalesce(m.body,''),coalesce(m.auth_method,''),
 coalesce(m.push_token,''),coalesce(m.smtp_security,''),coalesce(m.dns_resolve_type,''),coalesce(m.dns_resolve_server,''),
 m.cache_bust, m.conditions,coalesce(m.ip_family,''),m.maxredirects,m.resend_interval,
 coalesce(m.tls_ca,''),coalesce(m.tls_cert,''),coalesce(m.tls_key,''),m.ping_count,m.ping_per_request_timeout,
 coalesce(m.proxy_id,0),coalesce(p.protocol,''),coalesce(p.host,''),coalesce(p.port,0),coalesce(p.auth,0),coalesce(p.username,''),coalesce(p.password,'')
 from monitor m left join proxy p on p.id=m.proxy_id and p.active=1 order by m.weight,m.id`)
	if err != nil {
		return fmt.Errorf("read Kuma monitors: %w", err)
	}
	defer rows.Close()
	indexes := map[int64]int{}
	for rows.Next() {
		var m monitor
		var codes, conditions, family, scheme, host, user, password string
		var port, pingCount, pingTimeout int
		var auth bool
		err = rows.Scan(&m.ID, &m.Name, &m.Type, &m.Active, &m.Parent, &m.Interval, &m.Timeout, &m.MaxRetries, &m.RetryInterval,
			&m.URL, &m.Hostname, &m.Port, &m.Method, &m.Keyword, &m.InvertKeyword, &m.IgnoreTLS, &m.UpsideDown, &codes, &m.Headers, &m.Body, &m.AuthMethod,
			&m.PushToken, &m.SMTPSecurity, &m.DNSRecord, &m.DNSResolver, &m.CacheBust, &conditions, &family, &m.MaxRedirects, &m.ResendInterval,
			&m.TLSCa, &m.TLSCert, &m.TLSKey, &pingCount, &pingTimeout,
			&m.ProxyID, &scheme, &host, &port, &auth, &user, &password)
		if err != nil {
			return errors.New("invalid Kuma monitor fields")
		}
		if json.Unmarshal([]byte(codes), &m.Codes) != nil {
			return fmt.Errorf("monitor %d: invalid status list", m.ID)
		}
		if conditions != "[]" && conditions != "" || family != "" {
			return fmt.Errorf("monitor %d: custom conditions or IP family has no equivalent", m.ID)
		}
		if m.Type == "ping" {
			if pingCount != 1 {
				return fmt.Errorf("monitor %d: multiple pings per check have no equivalent", m.ID)
			}
			m.Timeout = float64(pingTimeout)
		}
		if m.ProxyID != 0 {
			if host == "" || port < 1 || port > 65535 || m.Type != "http" && m.Type != "keyword" {
				return fmt.Errorf("monitor %d: unavailable or unsupported proxy", m.ID)
			}
			proxy := url.URL{Scheme: scheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}
			if auth {
				proxy.User = url.UserPassword(user, password)
			}
			m.proxy = proxy.String()
		}
		indexes[m.ID] = len(b.MonitorList)
		m.NotificationIDList = make(map[int64]bool)
		b.MonitorList = append(b.MonitorList, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	tags, err := tx.QueryContext(ctx, `select mt.monitor_id,t.name,coalesce(mt.value,'') from monitor_tag mt left join tag t on mt.tag_id=t.id order by mt.id`)
	if err != nil {
		return err
	}
	defer tags.Close()
	for tags.Next() {
		var id int64
		var t tag
		if err := tags.Scan(&id, &t.Name, &t.Value); err != nil {
			return errors.New("invalid tag")
		}
		i, ok := indexes[id]
		if !ok {
			return errors.New("tag references a missing monitor")
		}
		b.MonitorList[i].Tags = append(b.MonitorList[i].Tags, t)
	}
	if err := tags.Err(); err != nil {
		return err
	}
	links, err := tx.QueryContext(ctx, "select monitor_id, notification_id from monitor_notification")
	if err != nil {
		return err
	}
	defer links.Close()
	for links.Next() {
		var monitorID, channelID int64
		if err := links.Scan(&monitorID, &channelID); err != nil {
			return err
		}
		i, ok := indexes[monitorID]
		if !ok {
			return errors.New("notification references a missing monitor")
		}
		b.MonitorList[i].NotificationIDList[channelID] = true
	}
	return links.Err()
}

var slugPattern = regexp.MustCompile("^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$")

func (b *backup) readPages(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `select id,slug,title,coalesce(description,''),theme,coalesce(footer_text,''),show_powered_by,
 not search_engine_index,published,coalesce(password,'')<>'' from status_page order by id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	pages := map[int64]int{}
	for rows.Next() {
		var p store.ImportPage
		var published, protected bool
		if err := rows.Scan(&p.ID, &p.Slug, &p.Name, &p.Description, &p.Theme, &p.FooterText, &p.ShowPoweredBy, &p.NoIndex, &published, &protected); err != nil {
			return errors.New("invalid status page")
		}
		if !published || protected {
			return fmt.Errorf("page %d: cannot publish a private or password-protected page", p.ID)
		}
		if !slugPattern.MatchString(p.Slug) || len(p.Name) > 120 || strings.TrimSpace(p.Name) == "" || utf8.RuneCountInString(p.Description) > 2000 || utf8.RuneCountInString(p.FooterText) > 500 || !slices.Contains([]string{"dark", "light", "auto"}, p.Theme) {
			return fmt.Errorf("page %d: incompatible slug, title, theme or text length", p.ID)
		}
		pages[p.ID] = len(b.pages)
		b.pages = append(b.pages, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	layout, err := tx.QueryContext(ctx, `select g.status_page_id,g.id,g.name,mg.monitor_id
 from "group" g left join monitor_group mg on mg.group_id=g.id
 where g.public=1 order by g.status_page_id,g.weight,g.id,mg.weight,mg.id`)
	if err != nil {
		return err
	}
	defer layout.Close()
	var previous int64
	for layout.Next() {
		var pageID, groupID int64
		var name string
		var id sql.NullInt64
		if err := layout.Scan(&pageID, &groupID, &name, &id); err != nil {
			return errors.New("invalid public group")
		}
		i, ok := pages[pageID]
		if !ok {
			return errors.New("public group references a missing page")
		}
		p := &b.pages[i]
		if previous != groupID {
			if strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > 80 || slices.Contains(p.Categories, name) {
				return fmt.Errorf("page %d: invalid or duplicate category", pageID)
			}
			p.Categories = append(p.Categories, name)
			previous = groupID
		}
		if id.Valid {
			p.Placements = append(p.Placements, store.Placement{MonitorID: id.Int64, Category: name})
		}
	}
	return layout.Err()
}
