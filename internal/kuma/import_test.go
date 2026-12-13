package kuma

import "testing"

func TestMonitorMapping(t *testing.T) {
	active := true
	paused := false
	redirects := 0
	for _, tc := range []struct {
		src    monitor
		target string
	}{
		{monitor{Type: "smtp", Hostname: "mail.example", Port: 465, SMTPSecurity: "secure"}, "smtps://mail.example:465"},
		{monitor{Type: "smtp", Hostname: "mail.example", Port: 25, SMTPSecurity: "nostarttls"}, "mail.example:25"},
		{monitor{Type: "ping", Hostname: "example.com"}, "example.com"},
		{monitor{Type: "dns", Hostname: "example.com", DNSRecord: "A"}, "example.com"},
		{monitor{Type: "push", PushToken: "test-token"}, "push"},
		{monitor{Type: "smtp", Hostname: "mail.example", Port: 587, SMTPSecurity: "starttls"}, ""},
		{monitor{Type: "dns", Hostname: "example.com", DNSRecord: "TXT"}, ""},
		{monitor{Type: "push", PushToken: "bad/token"}, ""},
		{monitor{Type: "http", URL: "https://example.com", Codes: []string{"200"}, MaxRedirects: &redirects}, ""},
		{monitor{Type: "http", URL: "https://example.com", Codes: []string{"200"}, TLSCa: "private"}, ""},
	} {
		src := tc.src
		src.Name, src.Active, src.Interval = "service", &active, 60
		got, err := src.convert()
		if tc.target == "" {
			if err == nil {
				t.Errorf("%s accepted incompatible settings", src.Type)
			}
			continue
		}
		if err != nil || got.Kind != src.Type || got.Target != tc.target || got.PushToken != src.PushToken {
			t.Errorf("%s mapping: %v", src.Type, err)
		}
	}
	b := backup{MonitorList: []monitor{
		{ID: 8, Name: "job", Type: "push", PushToken: "test-token", Parent: 7, Interval: 300, Active: &active},
		{ID: 7, Name: "jobs", Type: "group", Interval: 300, Active: &paused},
	}}
	data, err := b.convert()
	if err != nil || !data.Monitors[0].Paused || !data.Monitors[1].Paused {
		t.Fatalf("inherited pause: %v", err)
	}
	b.MonitorList[0].Type = "group"
	if _, err := b.convert(); err == nil {
		t.Fatal("nested group accepted")
	}
}
