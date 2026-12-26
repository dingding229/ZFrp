package stats

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
)

func TestTunnelTrafficTodayDistinguishesMissingAndZero(t *testing.T) {
	m, _ := testModule(t, "Asia/Kathmandu")
	// 18:15 UTC starts December 27 in the panel's UTC+05:45 timezone.
	at := at("2026-12-26T18:20:00Z")
	sqlOK(t, m, `INSERT INTO traffic_daily (day,frps_id,node_id,tunnel_id,bytes_in,bytes_out) VALUES
  ('2026-12-26','s1','client','t1',90,90),
  ('2026-12-26','s1','client','yesterday-only',900,900),
  ('2026-12-27','s1','client','t1',15,25),
  ('2026-12-27','s2','client','t1',3,5),
  ('2026-12-27','s1','client','idle',0,0),
  ('2026-12-27','s1','client','not-requested',7,11),
  ('2026-12-28','s1','client','t1',700,1100)`)
	ids := []string{"t1", "t1", "idle", "never-sampled", "yesterday-only"}
	got, err := m.tunnelTrafficOn(t.Context(), ids, at)
	if err != nil || len(got) != 4 || got["t1"] == nil || *got["t1"] != (Traffic{18, 30}) || got["idle"] == nil || *got["idle"] != (Traffic{}) {
		t.Fatalf("today's totals: %+v (%v)", got, err)
	}
	for _, id := range []string{"never-sampled", "yesterday-only"} {
		if v, present := got[id]; !present || v != nil {
			t.Fatalf("missing %q was not represented as nil: %+v %v", id, v, present)
		}
	}
	encoded, err := json.Marshal(got)
	if err != nil || string(encoded) != `{"idle":{"bytes_in":0,"bytes_out":0},"never-sampled":null,"t1":{"bytes_in":18,"bytes_out":30},"yesterday-only":null}` {
		t.Fatalf("nullable amounts: %s (%v)", encoded, err)
	}
	// Still the previous day just before Kathmandu's midnight.
	got, err = m.tunnelTrafficOn(t.Context(), []string{"t1"}, at.Add(-6*time.Minute))
	if err != nil || got["t1"] == nil || *got["t1"] != (Traffic{90, 90}) {
		t.Fatalf("before local midnight: %+v %v", got, err)
	}
}

func TestTunnelTrafficTodayEmptyAndBounded(t *testing.T) {
	incomplete := New(Deps{})
	got, err := incomplete.TunnelTrafficToday(t.Context(), nil)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty page: %+v %v", got, err)
	}
	if _, err := incomplete.TunnelTrafficToday(t.Context(), []string{"t1"}); apierr.From(err).Status != 501 {
		t.Fatalf("missing stats should not fabricate data: %v", err)
	}
	if _, err := incomplete.TunnelTrafficToday(t.Context(), make([]string, maxTunnelTrafficBatch+1)); apierr.From(err).Status != 400 {
		t.Fatalf("oversize batch: %v", err)
	}
	m, _ := testModule(t, "UTC")
	if _, err := m.TunnelTrafficToday(t.Context(), []string{""}); apierr.From(err).Status != 400 {
		t.Fatalf("invalid ID: %v", err)
	}
	got, err = m.TunnelTrafficToday(t.Context(), []string{"never-sampled"})
	if v, present := got["never-sampled"]; err != nil || !present || v != nil {
		t.Fatalf("empty panel day: %+v %v", got, err)
	}
}
