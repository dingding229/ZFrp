package stats

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/settings"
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

// Range reports the effective bucket coverage, not whether any data was observed.
type Range struct {
	Granularity string
	From, To    time.Time
	Saturated   bool
}

type queryWindow struct {
	table     bucketTable
	span      Range
	low, high any
}

func bucketWindow(bt bucketTable, from, to time.Time, loc *time.Location) (queryWindow, error) {
	a, b, err := bounds(bt, from, to, loc)
	if err != nil {
		return queryWindow{}, err
	}
	return queryWindow{table: bt, span: effectiveRange(bt, from, to, loc), low: a, high: b}, nil
}

func retainedWindow(from, to, now time.Time, loc *time.Location, cfg settings.Settings, preferDay, autoDays bool) (queryWindow, error) {
	// Reject invalid or unbounded input even if the whole range would be clipped.
	if _, _, err := bounds(dayBuckets, from, to, loc); err != nil {
		return queryWindow{}, err
	}
	hourStart := hourCutoff(now, cfg.HourlyStatsDays)
	dayStart := firstInstant(dayCutoff(now, loc, cfg.DailyStatsDays), loc)
	hoursCover, daysCover := !from.Before(hourStart), !from.Before(dayStart)
	bt, cutoff := hourBuckets, hourStart
	switch {
	case hoursCover && daysCover:
		if preferDay || autoDays && fullDays(from, to, loc) {
			bt, cutoff = dayBuckets, dayStart
		}
	case daysCover || !hoursCover && dayStart.Before(hourStart):
		bt, cutoff = dayBuckets, dayStart
	}
	clipped := from.Before(cutoff)
	if clipped {
		from = cutoff
	}
	// If retention selected hours and clipped the past, a future end must
	// not make even the maximum retained history exceed the hour limit.
	// Keep up to the end of the current hour, which is an exclusive bound.
	if bt == hourBuckets && clipped && to.After(hour(now).Add(time.Hour)) {
		to = hour(now).Add(time.Hour)
	}
	if !from.Before(to) {
		// Entirely expired: anchor the empty range at the first retained bucket.
		span := effectiveRange(bt, cutoff, cutoff, loc)
		return queryWindow{table: bt, span: span}, nil
	}
	return bucketWindow(bt, from, to, loc)
}

func effectiveRange(bt bucketTable, from, to time.Time, loc *time.Location) Range {
	if bt == dayBuckets {
		start := from.In(loc).Format(time.DateOnly)
		end := to.In(loc).Format(time.DateOnly)
		endAt := firstInstant(end, loc)
		if !endAt.Equal(to) {
			date, _ := time.Parse(time.DateOnly, end)
			endAt = firstInstant(date.AddDate(0, 0, 1).Format(time.DateOnly), loc)
		}
		return Range{Granularity: "day", From: firstInstant(start, loc), To: endAt}
	}
	end := hour(to)
	if !end.Equal(to) {
		end = end.Add(time.Hour)
	}
	return Range{Granularity: "hour", From: hour(from), To: end}
}

// effectiveWindow is shared by both JSON results. Curves already have a
// granularity field, so only rankings need an effective_bucket field.
type effectiveWindow struct {
	EffectiveFrom time.Time `json:"effective_from"`
	EffectiveTo   time.Time `json:"effective_to"`
	Saturated     bool      `json:"saturated,omitempty"`
}

func (r Range) responseWindow() effectiveWindow {
	return effectiveWindow{EffectiveFrom: r.From.UTC(), EffectiveTo: r.To.UTC()}
}

func addBytes(a, b int64) int64 {
	if b <= 0 {
		return a
	}
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

func (t *Traffic) add(u Traffic) bool {
	saturated := u.BytesIn > math.MaxInt64-t.BytesIn || u.BytesOut > math.MaxInt64-t.BytesOut
	t.BytesIn = addBytes(t.BytesIn, u.BytesIn)
	t.BytesOut = addBytes(t.BytesOut, u.BytesOut)
	return saturated
}

// TotalMeasured reports whether at least one bucket was observed.
func (m *Module) TotalMeasured(ctx context.Context, s Scope, from, to time.Time) (Traffic, bool, error) {
	v, ok, _, err := m.TotalWithRange(ctx, s, from, to)
	return v, ok, err
}

// TotalWithRange also returns the actual bucket range and resolution used.
func (m *Module) TotalWithRange(ctx context.Context, s Scope, from, to time.Time) (Traffic, bool, Range, error) {
	return m.totalWithRangeAt(ctx, s, from, to, time.Now())
}

func (m *Module) totalWithRangeAt(ctx context.Context, s Scope, from, to, now time.Time) (Traffic, bool, Range, error) {
	if err := m.readiness(); err != nil {
		return Traffic{}, false, Range{}, err
	}
	loc, cfg, err := m.policy(ctx)
	if err != nil {
		return Traffic{}, false, Range{}, err
	}
	window, err := retainedWindow(from, to, now, loc, cfg, false, true)
	if err != nil {
		return Traffic{}, false, Range{}, err
	}
	if window.low == nil {
		return Traffic{}, false, window.span, nil
	}
	cond, args := where(window.table, window.low, window.high, s)
	rows, err := m.DB.QueryContext(ctx, `SELECT bytes_in,bytes_out FROM `+window.table.table+cond, args...)
	if err != nil {
		return Traffic{}, false, Range{}, err
	}
	defer rows.Close()
	var total Traffic
	var measured, saturated bool
	for rows.Next() {
		var v Traffic
		if err := rows.Scan(&v.BytesIn, &v.BytesOut); err != nil {
			return Traffic{}, false, Range{}, err
		}
		saturated = total.add(v) || saturated
		measured = true
	}
	window.span.Saturated = saturated
	return total, measured, window.span, rows.Err()
}

type point struct {
	At time.Time `json:"at"`
	Traffic
	MaxConns int64 `json:"max_conns"`
}

type series struct {
	effectiveWindow
	Granularity string  `json:"granularity"`
	Total       Traffic `json:"total"`
	Points      []point `json:"points"`
}

func (m *Module) traffic(ctx context.Context, g string, from, to time.Time, s Scope, loc *time.Location) (series, error) {
	bt := hourBuckets
	if g == "day" {
		bt = dayBuckets
	}
	window, err := bucketWindow(bt, from, to, loc)
	if err != nil {
		return series{}, err
	}
	return m.trafficWindow(ctx, window, s, loc)
}

func (m *Module) trafficWindow(ctx context.Context, window queryWindow, s Scope, loc *time.Location) (series, error) {
	bt := window.table
	out := series{effectiveWindow: window.span.responseWindow(), Granularity: window.span.Granularity, Points: []point{}}
	if window.low == nil {
		return out, nil
	}
	cond, args := where(bt, window.low, window.high, s)
	rows, err := m.DB.QueryContext(ctx, fmt.Sprintf(`SELECT %[1]s,bytes_in,bytes_out,max_conns FROM %[2]s%[3]s ORDER BY %[1]s`, bt.key, bt.table, cond), args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	var prevDay string
	var prevMS int64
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
		n := len(out.Points)
		if n == 0 || ms != prevMS || d != prevDay {
			if bt == dayBuckets {
				p.At = firstInstant(d, loc)
			} else {
				p.At = store.FromMillis(ms)
			}
			out.Points = append(out.Points, point{At: p.At})
			prevMS, prevDay = ms, d
			n++
		}
		out.Points[n-1].Traffic.add(p.Traffic)
		out.Points[n-1].MaxConns = max(out.Points[n-1].MaxConns, p.MaxConns)
		out.Saturated = out.Total.add(p.Traffic) || out.Saturated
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
	return m.handleTrafficAt(w, r, time.Now())
}

func (m *Module) handleTrafficAt(w http.ResponseWriter, r *http.Request, now time.Time) error {
	if err := m.readiness(); err != nil {
		return err
	}
	q := r.URL.Query()
	g := q.Get("granularity")
	if g == "" {
		g = "hour"
	}
	if g != "hour" && g != "day" {
		return apierr.BadRequest("granularity 必须是 hour 或 day")
	}
	loc, cfg, err := m.policy(r.Context())
	if err != nil {
		return err
	}
	from, to, err := queryRange(q, g, now, loc)
	if err != nil {
		return err
	}
	s := Scope{FrpsID: q.Get("frps_id"), NodeID: q.Get("node_id"), TunnelID: q.Get("tunnel_id")}
	for _, v := range []string{s.FrpsID, s.NodeID, s.TunnelID} {
		if len(v) > 128 {
			return apierr.BadRequest("流量筛选 ID 过长")
		}
	}
	window, err := retainedWindow(from, to, now, loc, cfg, g == "day", false)
	if err != nil {
		return err
	}
	out, err := m.trafficWindow(r.Context(), window, s, loc)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}

type topItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Deleted   bool   `json:"deleted"`
	saturated bool
	Traffic
}

type topResponse struct {
	effectiveWindow
	EffectiveBucket string    `json:"effective_bucket"`
	Items           []topItem `json:"items"`
}

func (m *Module) topWithTable(ctx context.Context, by string, limit int, from, to time.Time, loc *time.Location, bt bucketTable) ([]topItem, error) {
	window, err := bucketWindow(bt, from, to, loc)
	if err != nil {
		return nil, err
	}
	return m.topWindow(ctx, by, limit, window)
}

func (m *Module) topWindow(ctx context.Context, by string, limit int, window queryWindow) ([]topItem, error) {
	if limit < 1 || limit > 50 {
		return nil, apierr.BadRequest("limit 必须在 1–50 之间")
	}
	if by == "node" && m.Nodes == nil {
		return nil, apierr.NotImplemented("stats.node_names")
	}
	if window.low == nil {
		return []topItem{}, nil
	}
	bt := window.table
	cond, args := where(bt, window.low, window.high, Scope{})
	out, err := m.rank(ctx, bt, by, cond, args, limit)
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

func (m *Module) rank(ctx context.Context, bt bucketTable, by, cond string, args []any, limit int) ([]topItem, error) {
	var col string
	switch by {
	case "node":
		col = "node_id"
	case "frps":
		col = "frps_id"
	case "tunnel":
		col = "tunnel_id"
	default:
		return nil, apierr.BadRequest("无效的流量排行维度")
	}
	rows, err := m.DB.QueryContext(ctx, fmt.Sprintf(`SELECT %[1]s,bytes_in,bytes_out FROM %[2]s%[3]s ORDER BY %[1]s`, col, bt.table, cond), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]topItem, 0, limit)
	var group topItem
	compare := func(a, b topItem) int {
		aTotal := uint64(a.BytesIn) + uint64(a.BytesOut)
		bTotal := uint64(b.BytesIn) + uint64(b.BytesOut)
		if aTotal != bTotal {
			return cmp.Compare(bTotal, aTotal)
		}
		return cmp.Compare(a.ID, b.ID)
	}
	finish := func() {
		if group.ID == "" {
			return
		}
		at, _ := slices.BinarySearchFunc(out, group, compare)
		if at >= limit {
			return
		}
		if len(out) == limit {
			out = out[:limit-1]
		}
		out = slices.Insert(out, at, group)
	}
	for rows.Next() {
		var v topItem
		if err := rows.Scan(&v.ID, &v.BytesIn, &v.BytesOut); err != nil {
			return nil, err
		}
		if v.ID != group.ID {
			finish()
			group = topItem{ID: v.ID}
		}
		group.saturated = group.Traffic.add(v.Traffic) || group.saturated
	}
	finish()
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
	return m.handleTopAt(w, r, time.Now())
}

func (m *Module) handleTopAt(w http.ResponseWriter, r *http.Request, now time.Time) error {
	if err := m.readiness(); err != nil {
		return err
	}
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
	loc, cfg, err := m.policy(r.Context())
	if err != nil {
		return err
	}
	from, to, err := queryRange(q, "hour", now, loc)
	if err != nil {
		return err
	}
	window, err := retainedWindow(from, to, now, loc, cfg, false, true)
	if err != nil {
		return err
	}
	items, err := m.topWindow(r.Context(), by, limit, window)
	if err != nil {
		return err
	}
	out := topResponse{effectiveWindow: window.span.responseWindow(), EffectiveBucket: window.span.Granularity, Items: items}
	for _, item := range items {
		out.Saturated = out.Saturated || item.saturated
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}
