package stats

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type bucketTable struct{ table, key string }

var hourBuckets = bucketTable{"traffic_hourly", "bucket_at"}
var dayBuckets = bucketTable{"traffic_daily", "day"}

const maxHours = 366 * 24
const maxDays = 3660

func hour(t time.Time) time.Time { return t.UTC().Truncate(time.Hour) }

// firstInstant finds the local date boundary, even when DST skips or repeats
// local midnight. The UTC date is used only to anchor the search interval.
func firstInstant(label string, loc *time.Location) time.Time {
	utc, _ := time.Parse(time.DateOnly, label)
	// Walk timezone intervals in chronological order. A backward offset
	// change near midnight can temporarily move the local date backwards,
	// so binary search over local date labels is not always monotonic.
	for cursor, limit := utc.Add(-48*time.Hour), utc.Add(48*time.Hour); cursor.Before(limit); {
		local := cursor.In(loc)
		_, offset := local.Zone()
		_, end := local.ZoneBounds()
		candidate := utc.Add(-time.Duration(offset) * time.Second)
		if candidate.Before(cursor) {
			candidate = cursor
		}
		if end.IsZero() || candidate.Before(end) {
			return candidate.In(loc)
		}
		cursor = end
	}
	return utc.In(loc)

}

func fullDays(from, to time.Time, loc *time.Location) bool {
	return from.Equal(firstInstant(from.In(loc).Format(time.DateOnly), loc)) && to.Equal(firstInstant(to.In(loc).Format(time.DateOnly), loc))
}

func bounds(bt bucketTable, from, to time.Time, loc *time.Location) (any, any, error) {
	if !from.Before(to) || from.Year() < 1970 || to.Year() > 9998 {
		return nil, nil, apierr.BadRequest("无效的流量查询时间范围")
	}
	if bt == hourBuckets {
		lo := hour(from)
		if to.After(lo.Add(maxHours * time.Hour)) {
			return nil, nil, apierr.BadRequest("按小时查询最多 366 天")
		}
		return store.Millis(lo), ceilMillis(to), nil
	}
	start, end := from.In(loc).Format(time.DateOnly), to.In(loc).Format(time.DateOnly)
	if !to.Equal(firstInstant(end, loc)) {
		date, _ := time.Parse(time.DateOnly, end)
		end = date.AddDate(0, 0, 1).Format(time.DateOnly)
	}
	startDate, _ := time.Parse(time.DateOnly, start)
	if end > startDate.AddDate(0, 0, maxDays).Format(time.DateOnly) {
		return nil, nil, apierr.BadRequest("按日查询最多 3660 天")
	}
	return start, end, nil
}

func ceilMillis(t time.Time) int64 {
	n := t.UnixMilli()
	if t.Nanosecond()%1_000_000 != 0 {
		n++
	}
	return n
}

func where(bt bucketTable, low, high any, s Scope) (string, []any) {
	query := " WHERE " + bt.key + ">=? AND " + bt.key + "<?"
	args := []any{low, high}
	for _, v := range []struct{ col, val string }{{"frps_id", s.FrpsID}, {"node_id", s.NodeID}, {"tunnel_id", s.TunnelID}} {
		if v.val != "" {
			query += " AND " + v.col + "=?"
			args = append(args, v.val)
		}
	}
	return query, args
}

func (m *Module) Total(ctx context.Context, s Scope, from, to time.Time) (Traffic, error) {
	total, _, err := m.TotalMeasured(ctx, s, from, to)
	return total, err
}

// TotalMeasured also reports whether at least one bucket was observed. Use this
// when a consumer needs to distinguish an observed zero from missing data.
func (m *Module) TotalMeasured(ctx context.Context, s Scope, from, to time.Time) (Traffic, bool, error) {
	loc, _, err := m.policy(ctx)
	if err != nil {
		return Traffic{}, false, err
	}
	bt := hourBuckets
	if fullDays(from, to, loc) {
		bt = dayBuckets
	}
	a, b, err := bounds(bt, from, to, loc)
	if err != nil {
		return Traffic{}, false, err
	}
	cond, args := where(bt, a, b, s)
	var total Traffic
	var count int64
	err = m.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes_in),0),COALESCE(SUM(bytes_out),0),COUNT(*) FROM `+bt.table+cond, args...).Scan(&total.BytesIn, &total.BytesOut, &count)
	return total, count > 0, err
}

type point struct {
	At time.Time `json:"at"`
	Traffic
	MaxConns int64 `json:"max_conns"`
}

type series struct {
	Granularity string  `json:"granularity"`
	Total       Traffic `json:"total"`
	Points      []point `json:"points"`
}

func (m *Module) traffic(ctx context.Context, g string, from, to time.Time, s Scope, loc *time.Location) (series, error) {
	out := series{Granularity: g, Points: []point{}}
	bt := hourBuckets
	if g == "day" {
		bt = dayBuckets
	}
	a, b, err := bounds(bt, from, to, loc)
	if err != nil {
		return out, err
	}
	cond, args := where(bt, a, b, s)
	rows, err := m.DB.QueryContext(ctx, fmt.Sprintf(`SELECT %[1]s,SUM(bytes_in),SUM(bytes_out),MAX(max_conns) FROM %[2]s%[3]s GROUP BY %[1]s ORDER BY %[1]s`, bt.key, bt.table, cond), args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var p point
		var ms int64
		var d string
		var key any = &ms
		if bt == dayBuckets {
			key = &d
		}
		if err := rows.Scan(key, &p.BytesIn, &p.BytesOut, &p.MaxConns); err != nil {
			return out, err
		}
		if bt == dayBuckets {
			p.At = firstInstant(d, loc)
		} else {
			p.At = store.FromMillis(ms)
		}
		if p.BytesIn > math.MaxInt64-out.Total.BytesIn || p.BytesOut > math.MaxInt64-out.Total.BytesOut {
			return out, fmt.Errorf("stats: traffic total overflow")
		}
		out.Total.BytesIn += p.BytesIn
		out.Total.BytesOut += p.BytesOut
		out.Points = append(out.Points, p)
	}
	return out, rows.Err()
}

func queryRange(q url.Values, g string, now time.Time, loc *time.Location) (from, to time.Time, err error) {
	to = now
	if q.Has("to") {
		to, err = time.Parse(time.RFC3339Nano, q.Get("to"))
		if err != nil {
			return from, to, apierr.BadRequest("to 应为 RFC3339 时间")
		}
	}
	if q.Has("from") {
		from, err = time.Parse(time.RFC3339Nano, q.Get("from"))
		if err != nil {
			return from, to, apierr.BadRequest("from 应为 RFC3339 时间")
		}
	} else if g == "day" {
		label, _ := time.Parse(time.DateOnly, to.In(loc).Format(time.DateOnly))
		if to.Equal(firstInstant(label.Format(time.DateOnly), loc)) {
			label = label.AddDate(0, 0, -1)
		}
		from = firstInstant(label.AddDate(0, 0, -6).Format(time.DateOnly), loc)
	} else {
		from = hour(to).Add(-23 * time.Hour)
		if to.Equal(hour(to)) {
			from = from.Add(-time.Hour)
		}
	}
	return from, to, nil
}

func (m *Module) handleTraffic(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	g := q.Get("granularity")
	if g == "" {
		g = "hour"
	}
	if g != "hour" && g != "day" {
		return apierr.BadRequest("granularity 必须是 hour 或 day")
	}
	loc, _, err := m.policy(r.Context())
	if err != nil {
		return err
	}
	from, to, err := queryRange(q, g, time.Now(), loc)
	if err != nil {
		return err
	}
	s := Scope{FrpsID: q.Get("frps_id"), NodeID: q.Get("node_id"), TunnelID: q.Get("tunnel_id")}
	for _, v := range []string{s.FrpsID, s.NodeID, s.TunnelID} {
		if len(v) > 128 {
			return apierr.BadRequest("流量筛选 ID 过长")
		}
	}
	out, err := m.traffic(r.Context(), g, from, to, s, loc)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}

type topItem struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
	Traffic
}

func (m *Module) top(ctx context.Context, by string, limit int, from, to time.Time, loc *time.Location) ([]topItem, error) {
	bt := hourBuckets
	// Long ranges use daily resolution; fully aligned local days always use the
	// day table, even for zones with fractional UTC offsets.
	if fullDays(from, to, loc) || to.Sub(from) > maxHours*time.Hour {
		bt = dayBuckets
	}
	a, b, err := bounds(bt, from, to, loc)
	if err != nil {
		return nil, err
	}
	cond, args := where(bt, a, b, Scope{})
	out, err := m.rank(ctx, bt, by, cond, append(args, limit))
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]string, len(out))
	for i := range out {
		ids[i] = out[i].ID
	}
	names, err := m.names(ctx, by, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		name, ok := names[out[i].ID]
		if !ok {
			name = out[i].ID
		}
		out[i].Name, out[i].Deleted = name, !ok
	}
	return out, nil
}

func (m *Module) rank(ctx context.Context, bt bucketTable, by, cond string, args []any) ([]topItem, error) {
	col := by + "_id"
	rows, err := m.DB.QueryContext(ctx, fmt.Sprintf(`SELECT %[1]s,SUM(bytes_in) AS bi,SUM(bytes_out) AS bo FROM %[2]s%[3]s
  GROUP BY %[1]s ORDER BY bi+bo DESC,%[1]s LIMIT ?`, col, bt.table, cond), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]topItem, 0)
	for rows.Next() {
		var v topItem
		if err := rows.Scan(&v.ID, &v.BytesIn, &v.BytesOut); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (m *Module) names(ctx context.Context, by string, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	switch by {
	case "tunnel":
		refs, err := m.Tunnels.Lookup(ctx, ids)
		if err != nil {
			return nil, err
		}
		for k, v := range refs {
			out[k] = v.Name
		}
	case "node":
		if m.Nodes == nil {
			return nil, apierr.NotImplemented("stats.node_names")
		}
		for _, id := range ids {
			v, err := m.Nodes.Get(ctx, id)
			if err != nil {
				if apierr.From(err).Status == http.StatusNotFound {
					continue
				}
				return nil, err
			}
			out[id] = v.Name
		}
	case "frps":
		if m.Servers == nil {
			return nil, apierr.NotImplemented("stats.frps_names")
		}
		for _, id := range ids {
			v, err := m.Servers.Get(ctx, m.DB, id)
			if err != nil {
				if apierr.From(err).Status == http.StatusNotFound {
					continue
				}
				return nil, err
			}
			out[id] = v.Name
		}
	}
	return out, nil
}

func (m *Module) handleTop(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	by := q.Get("by")
	if by == "" {
		by = "tunnel"
	}
	if by != "tunnel" && by != "node" && by != "frps" {
		return apierr.BadRequest("by 必须是 tunnel、node 或 frps")
	}
	limit := 10
	if q.Has("limit") {
		n, err := strconv.Atoi(strings.TrimSpace(q.Get("limit")))
		if err != nil || n < 1 || n > 50 {
			return apierr.BadRequest("limit 必须在 1–50 之间")
		}
		limit = n
	}
	loc, _, err := m.policy(r.Context())
	if err != nil {
		return err
	}
	from, to, err := queryRange(q, "hour", time.Now(), loc)
	if err != nil {
		return err
	}
	items, err := m.top(r.Context(), by, limit, from, to, loc)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, struct {
		Items []topItem `json:"items"`
	}{items})
}
