package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"uppies/internal/store"
)

func TestImportKumaSQLite(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	src := filepath.Join(dir, "Kuma #1.db")
	dst := filepath.Join(dir, "uppies.db")
	db, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
 create table monitor(id integer primary key, name, type, active default 1, parent, interval default 60,
 timeout default 12, maxretries default 2, retry_interval default 15, url, hostname, port, method default 'GET',
 keyword, invert_keyword default 0, ignore_tls default 0, upside_down default 0, accepted_statuscodes_json default '["200-299","401"]',
 headers, body, auth_method, push_token, smtp_security, dns_resolve_type, dns_resolve_server, cache_bust default 0,
 conditions default '[]', ip_family, maxredirects default 10, resend_interval default 0,
 tls_ca, tls_cert, tls_key, ping_count default 1, ping_per_request_timeout default 2, proxy_id, weight default 100);
 create table proxy(id,protocol,host,port,auth,username,password,active);
 insert into proxy values(2,'socks5','proxy.example',1080,0,null,null,1);
 insert into monitor(id,name,type) values(7,'services','group');
 insert into monitor(id,name,type,url,keyword,parent,headers,proxy_id) values(42,'site','keyword','https://example.com','ready',7,'{"X-Test":"ok"}',2);
 insert into monitor(id,name,type,hostname,port,active) values(99,'site','port','::1',443,0);
 create table tag(id,name);
 create table monitor_tag(id,monitor_id,tag_id,value);
 insert into tag values(1,'env');
 insert into monitor_tag values(12,42,1,'prod');
 create table notification(id,active,config);
 insert into notification values(11,1,'{"type":"webhook","webhookURL":"https://example.com/notify"}');
 create table monitor_notification(monitor_id,notification_id);
 insert into monitor_notification values(42,11);
 create table status_page(id,slug,title,description,theme,footer_text,show_powered_by,search_engine_index,published,password);
 insert into status_page values(31,'a','A','intro','dark','footer',0,0,1,null),(32,'b','B','','auto','',1,1,1,null);
 create table "group"(id,status_page_id,public,name,weight);
 insert into "group" values(14,31,1,'main',30),(9,31,1,'first',1),(15,32,1,'other',0),(16,32,0,'private',1);
 create table monitor_group(id,group_id,monitor_id,weight);
 insert into monitor_group values(1,14,42,20),(2,14,99,10),(3,15,42,1),(4,16,7,0);
 `)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := runImport(ctx, src, store.SQLite, dst, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("preview touched destination")
	}
	if err := runImport(ctx, src, store.SQLite, src, true); err == nil {
		t.Fatal("same database accepted")
	}
	if err := runImport(ctx, src, store.SQLite, dst, true); err != nil {
		t.Fatal(err)
	}
	if err := runImport(ctx, src, store.SQLite, dst, true); err == nil {
		t.Fatal("repeat import accepted")
	}
	after, err := os.ReadFile(src)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("source changed")
	}
	st, err := store.Open(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ms, err := st.Monitors(ctx)
	if err != nil || len(ms) != 3 {
		t.Fatalf("monitors %d: %v", len(ms), err)
	}
	group, web, tcp := ms[0], ms[1], ms[2]
	if group.Kind != "group" || len(group.MemberIDs) != 1 || group.MemberIDs[0] != web.ID {
		t.Fatal("group members lost")
	}
	if web.Kind != "http" || web.Keyword != "ready" || web.Tags != "env:prod" || web.TimeoutMs != 12000 || web.Retries != 2 || web.RetryIntervalS != 15 || web.AcceptedStatusCodes != "200-299,401" || web.SOCKSProxy != "socks5://proxy.example:1080" || web.HTTPHeaders != `{"X-Test":"ok"}` {
		t.Fatal("incorrect HTTP mapping")
	}
	if !tcp.Paused || tcp.Target != "[::1]:443" || tcp.Kind != "tcp" {
		t.Fatal("incorrect TCP mapping")
	}
	channels, err := st.MonitorChannels(ctx, web.ID)
	if err != nil || len(channels) != 1 || channels[0].Kind != "webhook" {
		t.Fatal("missing assigned channel")
	}
	if others, err := st.MonitorChannels(ctx, tcp.ID); err != nil || len(others) != 0 {
		t.Fatal("unexpected channel assignment")
	}
	pages, err := st.Projects(ctx)
	if err != nil || len(pages) != 2 || pages[0].Description != "intro" || !pages[0].NoIndex || pages[0].ShowPoweredBy {
		t.Fatal("page metadata lost")
	}
	cats, a, err := st.PageLayout(ctx, pages[0].ID)
	if err != nil || strings.Join(cats, ",") != "first,main" || len(a) != 2 || a[0].MonitorID != tcp.ID || a[1].MonitorID != web.ID {
		t.Fatal("page order lost")
	}
	_, b, err := st.PageLayout(ctx, pages[1].ID)
	if err != nil || len(b) != 1 || b[0].MonitorID != web.ID {
		t.Fatal("shared placement lost or private group leaked")
	}

	for _, change := range []string{"update status_page set password='private'", "update status_page set password=null,published=0"} {
		db, err := sql.Open("sqlite", src)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(change); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if err := runImport(ctx, src, store.SQLite, dst, false); err == nil || !strings.Contains(err.Error(), "private") {
			t.Fatalf("private page: %v", err)
		}
	}
}

func TestImportKumaJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "backup.json")
	dst := filepath.Join(dir, "out.db")
	data := `{"version":"1.23.16","monitorList":[{"id":21,"name":"site","type":"http","active":true,"url":"https://example.com","interval":60,"accepted_statuscodes":["200-299"],"method":"HEAD","ignoreTls":true,"tags":[{"name":"public"}]}]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if code := importKuma([]string{"-apply", "-db-backend", "sqlite", "-db", dst, path}); code != 0 {
		t.Fatal(code)
	}
	st, err := store.Open(t.Context(), dst)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ms, err := st.Monitors(t.Context())
	if err != nil || len(ms) != 1 || ms[0].HTTPMethod != "HEAD" || !ms[0].IgnoreTLSErrors || ms[0].RetryIntervalS != 60 || ms[0].TimeoutMs != 48000 {
		t.Fatal("legacy mapping")
	}
	for _, bad := range []string{"{}", strings.Replace(data, "HEAD", "POST", 1), strings.Replace(data, "http\"", "docker\"", 1), strings.Replace(data, "https://example.com", "secret-value", 1)} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if err := runImport(t.Context(), path, store.SQLite, dst, false); err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Fatal("bad source accepted or leaked")
		}
	}
}
