package stats

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

func TestShorterDailyRetentionUsesHoursForWholeDays(t *testing.T) {
	m, _ := testModule(t, "UTC")
	m.Settings = testSettings{Timezone: "UTC", HourlyStatsDays: 30, DailyStatsDays: 7}
	now := at("2026-12-26T20:34:00Z")
	end := firstInstant(now.Format(time.DateOnly), time.UTC)
	from := end.AddDate(0, 0, -20)
	recent := end.AddDate(0, 0, -1)
	// The old hour survives while its day has expired. The overlapping values
	// must not be counted twice and a stale hourly row must never be exposed.
	cutoff := hourCutoff(now, 30)
	sqlOK(t, m, fmt.Sprintf(`INSERT INTO traffic_hourly (bucket_at,frps_id,node_id,tunnel_id,bytes_in,bytes_out) VALUES
  (%d,'s1','client','t1',11,7),(%d,'s1','client','t1',19,13),(%d,'s1','client','t1',999,999)`,
		store.Millis(from.Add(time.Hour)), store.Millis(recent.Add(time.Hour)), store.Millis(cutoff.Add(-time.Hour))))
	sqlOK(t, m, fmt.Sprintf(`INSERT INTO traffic_daily (day,frps_id,node_id,tunnel_id,bytes_in,bytes_out) VALUES
  ('%s','s1','client','t1',19,13)`, recent.Format(time.DateOnly)))
	want := Traffic{30, 20}
	for _, start := range []time.Time{from, cutoff.Add(-24 * time.Hour)} {
		value, measured, span, err := m.totalWithRangeAt(t.Context(), Scope{}, start, end, now)
		wantStart := start
		if start.Before(cutoff) {
			wantStart = cutoff
		}
		if err != nil || !measured || value != want || span.Granularity != "hour" || !span.From.Equal(wantStart) || !span.To.Equal(end) {
			t.Fatalf("total from %s: %+v measured %v range %+v err %v", start, value, measured, span, err)
		}
	}
	// HTTP curves explicitly requesting day and top both report their fallback.
	h := http.NewServeMux()
	for path, handle := range map[string]func(http.ResponseWriter, *http.Request, time.Time) error{
		"/stats/traffic": m.handleTrafficAt, "/stats/top": m.handleTopAt,
	} {
		h.HandleFunc("/api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
			if err := handle(w, r, now); err != nil {
				t.Errorf("%s: %v", r.URL, err)
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
	}
	params := url.Values{"from": {from.Format(time.RFC3339)}, "to": {end.Format(time.RFC3339)}}.Encode()
	var curve series
	w := callStats(t, h, "/stats/traffic?granularity=day&"+params, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &curve); err != nil || curve.Total != want || curve.Granularity != "hour" || !curve.EffectiveFrom.Equal(from) || len(curve.Points) != 2 {
		t.Fatalf("curve %s: %v", w.Body, err)
	}
	var top topResponse
	w = callStats(t, h, "/stats/top?"+params, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &top); err != nil || top.EffectiveBucket != "hour" || !top.EffectiveFrom.Equal(from) || len(top.Items) != 1 || top.Items[0].Traffic != want {
		t.Fatalf("top %s: %v", w.Body, err)
	}
	// Fully expired results are empty even before the cleanup job runs.
	expired := url.Values{"from": {cutoff.Add(-24 * time.Hour).Format(time.RFC3339)}, "to": {cutoff.Format(time.RFC3339)}}.Encode()
	w = callStats(t, h, "/stats/traffic?"+expired, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &curve); err != nil || len(curve.Points) != 0 || curve.Points == nil || curve.Total != (Traffic{}) || !curve.EffectiveFrom.Equal(cutoff) || !curve.EffectiveTo.Equal(cutoff) {
		t.Fatalf("expired series %s: %v", w.Body, err)
	}
	w = callStats(t, h, "/stats/top?"+expired, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &top); err != nil || len(top.Items) != 0 || top.Items == nil || !top.EffectiveFrom.Equal(cutoff) || !top.EffectiveTo.Equal(cutoff) {
		t.Fatalf("expired top %s: %v", w.Body, err)
	}
}

func TestRetentionClipsAtPanelLocalDayWhenDailyHistoryIsLonger(t *testing.T) {
	m, _ := testModule(t, "Asia/Kathmandu")
	loc, err := m.Location(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	now := at("2026-12-26T20:00:00Z")
	cutoff := at("2026-11-27T18:15:00Z") // 30 natural days including December 27
	if dayCutoff(now, loc, 30) != "2026-11-28" {
		t.Fatalf("fixture cutoff date: %s", dayCutoff(now, loc, 30))
	}
	sqlOK(t, m, `INSERT INTO traffic_daily (day,frps_id,node_id,tunnel_id,bytes_in,bytes_out) VALUES
  ('2026-11-27','s1','client','t1',999,999),('2026-11-28','s1','client','t1',11,7)`)
	got, measured, span, err := m.totalWithRangeAt(t.Context(), Scope{}, cutoff.Add(-time.Hour), now, now)
	if err != nil || !measured || got != (Traffic{11, 7}) || span.Granularity != "day" || !span.From.Equal(cutoff) || !span.To.Equal(at("2026-12-27T18:15:00Z")) {
		t.Fatalf("clipped daily: %+v %v %+v %v", got, measured, span, err)
	}
	_, _, span, err = m.totalWithRangeAt(t.Context(), Scope{}, cutoff.Add(-2*time.Hour), cutoff.Add(-time.Hour), now)
	if err != nil || !span.From.Equal(cutoff) || !span.To.Equal(cutoff) {
		t.Fatalf("empty daily window: %+v %v", span, err)
	}
	if _, err := retainedWindow(now.AddDate(-20, 0, 0), now, now, loc, settings.Settings{HourlyStatsDays: 7, DailyStatsDays: 30}, false, true); err == nil {
		t.Fatal("retention should not bypass maximum requested range")
	}
}

func TestClippedHourHistoryWithFutureEnd(t *testing.T) {
	now := at("2026-12-26T20:34:00Z")
	w, err := retainedWindow(now.AddDate(-2, 0, 0), now.AddDate(0, 0, 15), now, time.UTC,
		settings.Settings{HourlyStatsDays: 365, DailyStatsDays: 7}, true, false)
	if err != nil || w.span.Granularity != "hour" || !w.span.From.Equal(hourCutoff(now, 365)) || !w.span.To.Equal(hour(now).Add(time.Hour)) {
		t.Fatalf("unexpected hour coverage: %+v, %v", w.span, err)
	}
}
