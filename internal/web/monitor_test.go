package web

import (
	"context"
	"fmt"
	"image/png"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"uppies/internal/health"
	"uppies/internal/store"
)

func TestPercentileUsesTheNearestRank(t *testing.T) {
	hundred := make([]int64, 100)
	for i := range hundred {
		hundred[i] = int64(i + 1)
	}
	cases := []struct {
		sorted []int64
		p      int
		want   int64
	}{
		{nil, 99, 0},
		{[]int64{7}, 90, 7},
		{[]int64{10, 20, 30, 40}, 50, 20},
		{[]int64{10, 20, 30, 40}, 90, 40},
		{hundred, 90, 90},
		{hundred, 95, 95},
		{hundred, 99, 99},
	}
	for _, c := range cases {
		if got := percentile(c.sorted, c.p); got != c.want {
			t.Errorf("p%d of %d values: got %d, want %d", c.p, len(c.sorted), got, c.want)
		}
	}
}

func TestBadgeValueFitsFourCharacters(t *testing.T) {
	cases := []struct {
		ms          int64
		known       bool
		value, unit string
	}{
		{0, false, "--", "ms"},
		{42, true, "42", "ms"},
		{9999, true, "9999", "ms"},
		{12345, true, "12.3", "s"},
		{60000, true, "60.0", "s"},
	}
	for _, c := range cases {
		if value, unit := badgeValue(c.ms, c.known); value != c.value || unit != c.unit {
			t.Errorf("%d ms: got %q %q, want %q %q", c.ms, value, unit, c.value, c.unit)
		}
	}
}

func TestPercentileBadgeIsDeterministicAnd88By31(t *testing.T) {
	latencies := []int64{40, 50, 60, 70, 142}
	first := percentileBadge(99, latencies, stateOK)
	if second := percentileBadge(99, latencies, stateOK); first != second {
		t.Fatal("the same input gave two different images")
	}
	for _, want := range []string{`width="88" height="31"`, `aria-label="p99 response time over 24 hours: 142 ms"`, badgeColours[stateOK], `stroke="` + badgeDarkAccents[stateOK] + `"`} {
		if !strings.Contains(first, want) {
			t.Errorf("badge is missing %q", want)
		}
	}
	// Nothing in the image depends on a font being installed.
	for _, unwanted := range []string{"<text", "font"} {
		if strings.Contains(first, unwanted) {
			t.Errorf("badge contains %q", unwanted)
		}
	}
	if other := percentileBadge(99, []int64{40, 50, 60, 70, 143}, stateOK); other == first {
		t.Error("a different value gave the same image")
	}
	if empty := percentileBadge(90, nil, stateNone); !strings.Contains(empty, "p90 response time over 24 hours: no data") {
		t.Errorf("badge without data: %q", empty)
	}
}

func TestStateAndUptimeBadgesAndTheirOptions(t *testing.T) {
	up := drawBadge(statusSpec("Acme Payments API", stateOK, "up"))
	if !strings.Contains(up, `aria-label="Acme Payments API is up"`) || !strings.Contains(up, badgeColours[stateOK]) {
		t.Errorf("state badge: %q", up)
	}
	// The SVG preserves names that contain punctuation in its accessible text.
	named := drawBadge(statusSpec("Acme & Sons", stateOK, "up"))
	if !strings.Contains(named, `aria-label="Acme &amp; Sons is up"`) {
		t.Errorf("status badge name was not escaped: %s", named)
	}
	// A name is cut to what fits the label, in the letters the font has.
	if got := badgeWord("Acme Payments API", 9); got != "acme paym" {
		t.Errorf("name on a badge: got %q, want %q", got, "acme paym")
	}
	if got := badgeWord("日本 <b>ok</b>", 4); got != "bok" {
		t.Errorf("a label keeps only what can be drawn: got %q, want %q", got, "bok")
	}
	cases := []struct{ uptime, value, title string }{
		{"99.94% uptime", "99.94%", "uptime of api over 30 days: 99.94%"},
		{"100% uptime", "100%", "uptime of api over 30 days: 100%"},
		{"no data yet", "--", "uptime of api over 30 days: no data"},
	}
	history := make([]dayCell, 30)
	for _, c := range cases {
		spec := uptimeSpec("api", c.uptime, history, stateOK)
		if spec.Value != c.value || spec.Title != c.title || spec.Window != "30d" {
			t.Errorf("%q: got value %q window %q title %q, want %q, 30d and %q", c.uptime, spec.Value, spec.Window, spec.Title, c.value, c.title)
		}
	}
	// Options change the look and never the numbers. The same options give the same image.
	spec := uptimeSpec("api", "99.94% uptime", history, stateOK)
	light := badgeOptions(spec, url.Values{"theme": {"light"}, "label": {"Live!!"}})
	if !light.Light || light.Label != "live" || light.Value != spec.Value {
		t.Errorf("options: got %+v", light)
	}
	if drawBadge(light) == drawBadge(spec) || drawBadge(light) != drawBadge(light) {
		t.Error("a light badge must differ from a dark one, and be the same each time")
	}
	for query, want := range map[string]int{"": 90, "days=7": 7, "days=0": 90, "days=9999": 90, "days=abc": 90} {
		values, _ := url.ParseQuery(query)
		if got := badgeDays(values, 90); got != want {
			t.Errorf("days from %q: got %d, want %d", query, got, want)
		}
	}
}

func TestBadgeGraphsKeepGapsAndOlderOutages(t *testing.T) {
	history := make([]dayCell, 365)
	history[0] = dayCell{State: stateDown}
	history[1] = dayCell{State: stateOK}
	history[364] = dayCell{State: stateOK}
	bars := badgeRectPath(badgeBars(history))
	if strings.Count(bars, "M") != 2 || !strings.Contains(bars, "M1 23h2v7") || !strings.Contains(bars, "M83 8h3v22") {
		t.Errorf("badge bars should keep the early outage and leave missing periods empty: %s", bars)
	}

	buckets := []store.CheckBucket{
		{StartMs: 0, Checks: 1, LatencyAvgMs: 0},
		{StartMs: detailBucketMs, Checks: 1, LatencyAvgMs: 75},
		{StartMs: 2 * detailBucketMs, Checks: 1, Failures: 1},
		{StartMs: 3 * detailBucketMs, Checks: 1, LatencyAvgMs: 25},
	}
	spec := lineSpec("api", buckets, 0, stateOK)
	path := badgeLinePath(spec.Line)
	if spec.Value != "75ms" || strings.Count(path, "M") != 2 || strings.Count(path, "L") != 1 {
		t.Errorf("badge line should include zero latency and break at failed buckets: %+v", spec)
	}
	if zero := lineSpec("api", buckets[:1], 0, stateOK); zero.Value != "0ms" || len(zero.Line) == 0 {
		t.Errorf("a zero-latency check still has a value and a dot: %+v", zero)
	}
	if empty := lineSpec("api", buckets[2:3], 0, stateDown); empty.Value != "--" || len(empty.Line) != 0 {
		t.Errorf("a failed check cannot produce a latency value or a line: %+v", empty)
	}
}

func TestBadgeTextDrawsOneRectanglePerRunOfPixels(t *testing.T) {
	// A dash is one row of five pixels: one rectangle, three rows down.
	if got, want := badgeRectPath(badgeTextRects("-", 10, 20, 2)), "M10 26h10v2h-10z"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := badgeTextWidth("p99", 1); got != 17 {
		t.Errorf("width of p99: got %d, want 17", got)
	}
}

func TestMonitorDetailPagesAndBadges(t *testing.T) {
	ctx := context.Background()
	s := newSite(t)
	projectID, err := s.store.CreateProject(ctx, "acme", "Acme", 1)
	if err != nil {
		t.Fatal(err)
	}
	monitor := store.Monitor{
		Name: "api", Kind: "http", Target: "https://api.acme.example/health",
		IntervalS: 60, TimeoutMs: 10_000, Retries: 2, RetryIntervalS: 20, RecoveryChecks: 1,
	}
	apiID, err := s.createShown(ctx, projectID, monitor, 1)
	if err != nil {
		t.Fatal(err)
	}
	monitor.Name = "internal queue"
	hiddenID, err := s.store.CreateMonitor(ctx, monitor, 1) // on no status page
	if err != nil {
		t.Fatal(err)
	}
	nowMs := time.Now().UnixMilli()
	tracker := health.Tracker{Status: health.Up}
	var previousAtMs int64
	for i, latency := range []int64{80, 120, 100, 4000} {
		check := store.CheckResult{
			MonitorID: apiID, AtMs: nowMs - int64(i+1)*60_000, PreviousAtMs: previousAtMs, OK: true, LatencyMs: latency, CoveredMs: 60_000,
			Step: health.Step{Tracker: tracker},
		}
		if err := s.store.RecordCheck(ctx, check); err != nil {
			t.Fatal(err)
		}
		previousAtMs = check.AtMs
	}
	failed := store.CheckResult{MonitorID: apiID, AtMs: nowMs - 10*60_000, PreviousAtMs: previousAtMs, Error: "dial tcp 10.0.0.7:443: refused", CoveredMs: 60_000, Step: health.Step{Tracker: tracker}}
	if err := s.store.RecordCheck(ctx, failed); err != nil {
		t.Fatal(err)
	}

	// The status page links each component to its own page.
	public := fmt.Sprintf("/s/acme/monitors/%d", apiID)
	if _, page := s.get(t, s.anonymous, "/s/acme"); !strings.Contains(page, `href="`+public+`"`) {
		t.Error("the status page does not link to the monitor's page")
	}
	status, page := s.get(t, s.anonymous, public)
	if status != http.StatusOK {
		t.Fatalf("public monitor page: got %d, want 200", status)
	}
	for _, want := range []string{"api", "p99, 24 h", "4000 ms", "p50, 24 h", "response time, last 24 hours", "<polyline"} {
		if !strings.Contains(page, want) {
			t.Errorf("public monitor page is missing %q", want)
		}
	}
	if strings.Contains(page, "badges-heading") || strings.Contains(page, "88x31.svg") || strings.Contains(page, "88x31.png") {
		t.Error("the public monitor page should leave badge previews and embed code to the admin builder")
	}
	// What a check failed with can name private hosts, so the public page never shows it.
	for _, unwanted := range []string{"10.0.0.7", "api.acme.example"} {
		if strings.Contains(page, unwanted) {
			t.Errorf("public monitor page shows %q", unwanted)
		}
	}
	for _, path := range []string{
		fmt.Sprintf("/s/acme/monitors/%d", hiddenID), fmt.Sprintf("/s/acme/monitors/%d/p99.svg", hiddenID),
		"/s/acme/monitors/999", public + "/p42.svg",
	} {
		if status, _ := s.get(t, s.anonymous, path); status != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", path, status)
		}
	}

	status, badge := s.get(t, s.anonymous, public+"/p99.svg")
	if status != http.StatusOK || !strings.Contains(badge, "p99 response time over 24 hours: 4000 ms") {
		t.Errorf("p99 badge: got %d %q", status, badge)
	}
	if _, again := s.get(t, s.anonymous, public+"/p99.svg"); again != badge {
		t.Error("the badge changed between two requests with the same data")
	}
	// One address serves every kind, for a component and for the whole page.
	for path, want := range map[string]string{
		public + "/88x31.svg":                       `aria-label="api is up"`,
		public + "/88x31.svg?show=p99":              "p99 response time over 24 hours: 4000 ms",
		public + "/88x31.svg?show=uptime&days=7":    "uptime of api over 7 days: 100%",
		"/s/acme/88x31.svg":                         `aria-label="Acme is up"`,
		"/s/acme/88x31.svg?show=uptime&theme=light": "uptime of Acme over 90 days: 100%",
	} {
		if status, image := s.get(t, s.anonymous, path); status != http.StatusOK || !strings.Contains(image, want) || !strings.Contains(image, `width="88" height="31"`) {
			t.Errorf("%s: got %d, want an 88x31 image with %q", path, status, want)
		}
	}
	for _, path := range []string{public + "/88x31.svg?show=nonsense", "/s/acme/88x31.svg?show=p99", "/s/nowhere/88x31.svg"} {
		if status, _ := s.get(t, s.anonymous, path); status != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", path, status)
		}
	}
	if _, p90 := s.get(t, s.anonymous, public+"/p90.svg"); !strings.Contains(p90, "p90 response time over 24 hours: 4000 ms") {
		t.Errorf("p90 of four values is the largest: %q", p90)
	}

	// The chart choices retain their windows, and the address can set the accent.
	for path, want := range map[string]string{
		public + "/88x31.svg?show=bars":          "uptime of api per day over 27 days",
		public + "/88x31.svg?show=line":          "highest half-hour average response time for api over 24 hours:",
		public + "/88x31.svg?show=p99&color=200": "hsl(200 45% 32%)",
	} {
		if status, image := s.get(t, s.anonymous, path); status != http.StatusOK || !strings.Contains(image, want) {
			t.Errorf("%s: got %d, want an image with %q", path, status, want)
		}
	}
	for _, path := range []string{
		public + "/88x31.png", public + "/88x31.png?show=bars", public + "/88x31.png?show=line",
		public + "/88x31.png?show=p95&color=200&label=api&theme=light", public + "/p99.png",
		"/s/acme/88x31.png", "/s/acme/88x31.png?show=uptime&theme=light&days=7",
	} {
		resp, err := s.anonymous.Get(s.server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" {
			t.Fatalf("%s: HTTP %d, type %q, decode error %v", path, resp.StatusCode, resp.Header.Get("Content-Type"), err)
		}
		if bounds := img.Bounds(); bounds.Dx() != 88 || bounds.Dy() != 31 {
			t.Errorf("%s: got size %v, want 88x31", path, bounds.Size())
		}
	}
	pngPath := public + "/88x31.png?show=p95"
	_, firstPNG := s.get(t, s.anonymous, pngPath)
	_, nextPNG := s.get(t, s.anonymous, pngPath)
	_, lightPNG := s.get(t, s.anonymous, pngPath+"&theme=light")
	if firstPNG != nextPNG || firstPNG == lightPNG {
		t.Error("the same data must give the same PNG, and theme changes must alter it")
	}
	for _, path := range []string{
		fmt.Sprintf("/s/acme/monitors/%d/88x31.png", hiddenID), public + "/88x31.png?show=invalid",
	} {
		if status, _ := s.get(t, s.anonymous, path); status != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", path, status)
		}
	}
	// The monitor's admin page has a builder that turns choices into the badge's address.
	_, builder := s.get(t, s.admin, fmt.Sprintf("/admin/monitors/%d?b_show=p95&b_theme=light&b_color=200&b_label=API!", apiID))
	if want := public + "/88x31.png?color=200&amp;label=api&amp;show=p95&amp;theme=light"; !strings.Contains(builder, want) {
		t.Errorf("badge builder: the page is missing the address %q", want)
	}
	if _, none := s.get(t, s.admin, fmt.Sprintf("/admin/monitors/%d", hiddenID)); !strings.Contains(none, "add this monitor to a status page in its editor to get a badge.") {
		t.Error("the builder of a monitor on no status page must say why there is no badge")
	}
	// The status page's settings list the badges of every component it shows, and of no other monitor.
	_, badges := s.get(t, s.admin, fmt.Sprintf("/admin/projects/%d/settings", projectID))
	if !strings.Contains(badges, public+"/88x31.png?show=uptime") || strings.Contains(badges, fmt.Sprintf("/monitors/%d/88x31.png", hiddenID)) {
		t.Error("the settings must list the badges of the components on the page, and none for a monitor that is not on it")
	}
	builderLink := fmt.Sprintf("/admin/monitors/%d?b_page=acme#pane-badges", apiID)
	if !strings.Contains(badges, builderLink) {
		t.Error("status page settings should link to the badge builder with the page selected")
	}
	// The admin page of a monitor opens on an overview, with the errors the public page leaves out.
	_, admin := s.get(t, s.admin, fmt.Sprintf("/admin/monitors/%d", apiID))
	for _, want := range []string{`data-pane="overview"`, `data-pane="settings"`, "latest checks", "dial tcp 10.0.0.7:443: refused", "p95, 24 h", fmt.Sprintf(`shown on <a href="/s/acme/monitors/%d">Acme</a>`, apiID), `class="admonition admonition-success"`} {
		if !strings.Contains(admin, want) {
			t.Errorf("admin monitor page is missing %q", want)
		}
	}
	if _, admin := s.get(t, s.admin, fmt.Sprintf("/admin/monitors/%d", hiddenID)); !strings.Contains(admin, "on no status page") {
		t.Error("the admin page of a monitor that no status page shows must say so")
	}
}

func TestResponseChartMarksFailuresAndGaps(t *testing.T) {
	// 1000 half hours after the epoch is 20:00 utc.
	first := int64(1000) * detailBucketMs
	buckets := []store.CheckBucket{
		{StartMs: first, Checks: 2, LatencyAvgMs: 50, LatencyMaxMs: 60},
		{StartMs: first + 2*detailBucketMs, Checks: 3, Failures: 3},
		{StartMs: first + 47*detailBucketMs, Checks: 4, Failures: 1, LatencyAvgMs: 100, LatencyMaxMs: 180},
	}
	line, slots, peak := responseChart(buckets, first, time.UTC)
	// The first point is half a slot in and halfway up, the last one touches the top margin.
	if line != "5.0,48.0 475.0,4.0" || peak != 100 || len(slots) != 48 {
		t.Fatalf("got line %q peak %d and %d slots", line, peak, len(slots))
	}
	want := map[int]chartSlot{
		0:  {Tip: "20:00: 50 ms on average, 60 ms at most"},
		1:  {Tip: "20:30: no checks"},
		2:  {Tip: "21:00: all 3 checks failed", Failed: true},
		47: {Tip: "19:30: 100 ms on average, 180 ms at most, 1 of 4 checks failed", Failed: true},
	}
	for i, w := range want {
		if slots[i] != w {
			t.Errorf("slot %d: got %+v, want %+v", i, slots[i], w)
		}
	}
}
