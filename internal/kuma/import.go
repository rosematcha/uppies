// Package kuma translates Uptime Kuma backups into an Uppies configuration.
package kuma

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"uppies/internal/alert"
	"uppies/internal/check"
	"uppies/internal/store"
)

type backup struct {
	MonitorList      []monitor
	NotificationList []notification
	pages            []store.ImportPage
}

type tag struct{ Name, Value string }

type monitor struct {
	ID, Parent, ProxyID                                       int64
	Name, Type, URL, Hostname                                 string
	Port, Interval, MaxRetries, RetryInterval, ResendInterval int
	Timeout                                                   float64
	Active                                                    *bool
	UpsideDown                                                bool

	Keyword, Method, Headers, Body, AuthMethod string
	TLSCa, TLSCert, TLSKey                     string
	IgnoreTLS, InvertKeyword, CacheBust        bool
	MaxRedirects                               *int
	Codes                                      []string `json:"accepted_statuscodes"`

	PushToken, SMTPSecurity string
	DNSRecord               string `json:"dns_resolve_type"`
	DNSResolver             string `json:"dns_resolve_server"`
	NotificationIDList      map[int64]bool
	Tags                    []tag
	proxy                   string
}

type notification struct {
	ID     int64
	Active *bool
	Config string
}

// Read never opens the destination or contacts a monitor.
func Read(ctx context.Context, path string) (store.ImportConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return store.ImportConfig{}, err
	}
	defer f.Close()
	reader := bufio.NewReader(f)
	magic, _ := reader.Peek(16)
	var source backup
	if string(magic) == "SQLite format 3\x00" {
		if err := source.readSQLite(ctx, path); err != nil {
			return store.ImportConfig{}, err
		}
	} else {
		const limit = 64 << 20
		b, err := io.ReadAll(io.LimitReader(reader, limit+1))
		if err != nil {
			return store.ImportConfig{}, err
		}
		if len(b) > limit || json.Unmarshal(b, &source) != nil || source.MonitorList == nil {
			return store.ImportConfig{}, errors.New("expected a Kuma SQLite snapshot or a monitorList JSON backup (up to 64 MiB)")
		}
	}
	return source.convert()
}

func (b backup) convert() (store.ImportConfig, error) {
	data := store.ImportConfig{Pages: b.pages, Assignments: make(map[int64][]int64)}
	channels := map[int64]bool{}
	for _, n := range b.NotificationList {
		if n.ID <= 0 || channels[n.ID] {
			return data, errors.New("invalid or duplicate notification ID")
		}
		ch, err := n.channel()
		if err != nil {
			return data, fmt.Errorf("notification %d: %w", n.ID, err)
		}
		channels[n.ID] = true
		data.Channels = append(data.Channels, ch)
	}
	indexes := map[int64]int{}
	for _, src := range b.MonitorList {
		_, exists := indexes[src.ID]
		if exists || src.ID <= 0 {
			return data, errors.New("invalid or duplicate monitor ID")
		}
		m, err := src.convert()
		if err != nil {
			return data, fmt.Errorf("monitor %d: %w", src.ID, err)
		}
		for id, on := range src.NotificationIDList {
			if !on {
				continue
			}
			if !channels[id] {
				return data, fmt.Errorf("monitor %d: missing notification %d", src.ID, id)
			}
			data.Assignments[m.ID] = append(data.Assignments[m.ID], id)
		}
		indexes[m.ID] = len(data.Monitors)
		data.Monitors = append(data.Monitors, m)
	}
	for i, src := range b.MonitorList {
		if src.Parent == 0 {
			continue
		}
		parent, ok := indexes[src.Parent]
		if !ok || data.Monitors[parent].Kind != check.KindGroup || src.Type == "group" {
			return data, fmt.Errorf("monitor %d: invalid or nested group", src.ID)
		}
		group := &data.Monitors[parent]
		group.MemberIDs = append(group.MemberIDs, src.ID)
		if group.Paused {
			data.Monitors[i].Paused = true
		}
	}
	return data, nil
}

func (src monitor) convert() (store.Monitor, error) {
	m := store.Monitor{ID: src.ID, Name: src.Name, Kind: src.Type, IntervalS: src.Interval,
		Retries: src.MaxRetries, RetryIntervalS: src.RetryInterval, RecoveryChecks: 1,
		AutoCreateIncident: store.IncidentAutomationOff, AutoResolveIncident: store.IncidentAutomationOff}
	if src.Active == nil || strings.TrimSpace(m.Name) == "" || len(m.Name) > 120 {
		return m, errors.New("missing active flag or invalid name")
	}
	m.Paused = !*src.Active
	if src.UpsideDown || src.CacheBust || src.ProxyID != 0 && src.proxy == "" {
		return m, errors.New("inverted checks, cache busting or unavailable proxy")
	}
	if m.RetryIntervalS == 0 {
		m.RetryIntervalS = m.IntervalS
	}
	if src.ResendInterval != 0 {
		return m, errors.New("repeated notifications have no equivalent")
	}
	if src.Timeout == 0 && (src.Type == "group" || src.Type == "push") {
		src.Timeout = 10
	}
	if src.Timeout == 0 {
		src.Timeout = float64(src.Interval) * 0.8
	}
	if m.IntervalS < 20 || m.IntervalS > 86400 || m.RetryIntervalS < 1 || m.RetryIntervalS > 3600 || m.Retries < 0 || m.Retries > 10 || src.Timeout < 1 || src.Timeout > 60 || float64(int(src.Timeout)) != src.Timeout {
		return m, errors.New("interval, retries or timeout outside Uppies limits")
	}
	m.TimeoutMs = int(src.Timeout) * 1000
	var tags []string
	for _, t := range src.Tags {
		label := t.Name
		if t.Value != "" {
			label += ":" + t.Value
		}
		if strings.Contains(label, ",") || strings.TrimSpace(t.Name) == "" {
			return m, errors.New("invalid tag name or comma in tag")
		}
		tags = append(tags, label)
	}
	m.Tags = strings.Join(tags, ", ")
	if utf8.RuneCountInString(m.Tags) > 1000 {
		return m, errors.New("tags exceed 1000 characters")
	}
	switch src.Type {
	case "http", "keyword":
		if src.MaxRedirects != nil && *src.MaxRedirects != 10 {
			return m, errors.New("custom redirect policy has no equivalent")
		}
		if src.TLSCa != "" || src.TLSCert != "" || src.TLSKey != "" {
			return m, errors.New("custom TLS certificates have no equivalent")
		}
		m.Kind = check.KindHTTP
		m.Target = src.URL
		m.HTTPMethod = src.Method
		if m.HTTPMethod == "" {
			m.HTTPMethod = "GET"
		}
		if !slices.Contains(check.HTTPMethods, m.HTTPMethod) || src.Body != "" || src.AuthMethod != "" && src.AuthMethod != "none" {
			return m, errors.New("unsupported HTTP method, request body or authentication")
		}
		if src.Type == "keyword" {
			if src.InvertKeyword || src.Keyword == "" || m.HTTPMethod != "GET" {
				return m, errors.New("unsupported keyword check")
			}
			m.Keyword = src.Keyword
		}
		m.IgnoreTLSErrors = src.IgnoreTLS
		m.HTTPHeaders = src.Headers
		if _, err := check.ParseHTTPHeaders(m.HTTPHeaders); err != nil {
			return m, errors.New("invalid HTTP headers")
		}
		m.SOCKSProxy = src.proxy
		if _, err := check.ParseSOCKSProxy(m.SOCKSProxy); err != nil {
			return m, errors.New("unsupported SOCKS proxy")
		}
		m.AcceptedStatusCodes = strings.Join(src.Codes, ",")
		if len(src.Codes) == 0 || check.ValidateHTTPStatusCodes(m.AcceptedStatusCodes) != nil {
			return m, errors.New("invalid or empty HTTP status ranges")
		}
	case "port", "smtp":
		if src.Hostname == "" || src.Port < 1 || src.Port > 65535 {
			return m, errors.New("invalid host or port")
		}
		m.Target = net.JoinHostPort(src.Hostname, strconv.Itoa(src.Port))
		if src.Type == "port" {
			m.Kind = check.KindTCP
		} else if src.SMTPSecurity == "secure" {
			m.Target = "smtps://" + m.Target
		} else if src.SMTPSecurity != "nostarttls" {
			return m, errors.New("SMTP STARTTLS has no equivalent")
		}
	case "ping":
		m.Target = src.Hostname
	case "dns":
		if src.DNSResolver != "" || src.DNSRecord != "" && src.DNSRecord != "A" {
			return m, errors.New("custom DNS resolver or record type has no equivalent")
		}
		m.Target = src.Hostname
	case "push":
		m.Target = m.Kind
		if src.PushToken == "" || url.PathEscape(src.PushToken) != src.PushToken || src.PushToken == "." || src.PushToken == ".." {
			return m, errors.New("invalid push token")
		}
		m.PushToken = src.PushToken
	case "group":
		m.Target = m.Kind
		m.GroupRule = store.GroupAnyDown
	default:
		return m, errors.New("unsupported monitor type")
	}
	if len(m.Target) > 2048 || check.ValidateTarget(m.Kind, m.Target) != nil {
		return m, errors.New("invalid target")
	}
	return m, nil
}

func (n notification) channel() (store.AlertChannel, error) {
	var cfg struct {
		Type, WebhookURL, DiscordWebhookURL, SlackWebhookURL    string
		WebhookContentType, HTTPMethod                          string
		WebhookAdditionalHeaders                                string
		SlackUseTemplate, SlackChannelNotify                    bool
		SlackChannel, ThreadID, PostName                        string
		DiscordUseMessageTemplate, DiscordSuppressNotifications bool
	}
	c := store.AlertChannel{ID: n.ID}
	if n.Active != nil && !*n.Active || json.Unmarshal([]byte(n.Config), &cfg) != nil {
		return c, errors.New("disabled or malformed channel")
	}
	c.Kind = cfg.Type
	switch cfg.Type {
	case "discord":
		if cfg.ThreadID != "" || cfg.PostName != "" || cfg.DiscordUseMessageTemplate || cfg.DiscordSuppressNotifications {
			return c, errors.New("custom Discord settings have no equivalent")
		}
		c.URL = cfg.DiscordWebhookURL
	case "slack":
		if cfg.SlackUseTemplate || cfg.SlackChannel != "" || cfg.SlackChannelNotify {
			return c, errors.New("custom Slack settings have no equivalent")
		}
		c.URL = cfg.SlackWebhookURL
	case "webhook":
		if cfg.HTTPMethod != "" && !strings.EqualFold(cfg.HTTPMethod, "POST") || cfg.WebhookContentType != "" && cfg.WebhookContentType != "json" || cfg.WebhookAdditionalHeaders != "" {
			return c, errors.New("custom webhook settings have no equivalent")
		}
		c.URL = cfg.WebhookURL
	default:
		return c, errors.New("unsupported provider")
	}
	if alert.ValidateURL(c.URL) != nil {
		return c, errors.New("invalid channel URL")
	}
	return c, nil
}
