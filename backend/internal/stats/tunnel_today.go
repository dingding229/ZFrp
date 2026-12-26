package stats

import (
	"context"
	"encoding/json"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
)

const maxTunnelTrafficBatch = 1000

// TunnelTrafficService is the stats side of an app adapter for the tunnel list.
// Pass only the IDs on the current page. No stats import is needed in tunnel.
type TunnelTrafficService interface {
	TunnelTrafficToday(ctx context.Context, tunnelIDs []string) (map[string]*Traffic, error)
}

var _ TunnelTrafficService = (*Module)(nil)

// TunnelTrafficToday reads today's panel-local daily bucket for all supplied
// IDs in one query. Every requested ID has an entry: nil for an unmeasured
// tunnel, or its measured amounts (including a genuine zero).
func (m *Module) TunnelTrafficToday(ctx context.Context, tunnelIDs []string) (map[string]*Traffic, error) {
	return m.tunnelTrafficOn(ctx, tunnelIDs, time.Now())
}

func (m *Module) tunnelTrafficOn(ctx context.Context, tunnelIDs []string, at time.Time) (map[string]*Traffic, error) {
	if len(tunnelIDs) > maxTunnelTrafficBatch {
		return nil, apierr.BadRequest("一次最多查询 1000 条隧道的流量")
	}
	out := make(map[string]*Traffic, len(tunnelIDs))
	if len(tunnelIDs) == 0 {
		return out, nil
	}
	if err := m.readiness(); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(tunnelIDs))
	for _, id := range tunnelIDs {
		if !validID(id) {
			return nil, apierr.BadRequest("无效的隧道标识")
		}
		if _, exists := out[id]; !exists {
			out[id] = nil
			ids = append(ids, id)
		}
	}
	loc, err := m.Location(ctx)
	if err != nil {
		return nil, err
	}
	// Use one parameter for IDs and the tunnel/day index instead of one SQL
	// query (or one placeholder) for each tunnel. Values can never become SQL.
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT tunnel_id,bytes_in,bytes_out FROM traffic_daily
     WHERE day=? AND tunnel_id IN (SELECT value FROM json_each(?))`, at.In(loc).Format(time.DateOnly), string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var v Traffic
		if err := rows.Scan(&id, &v.BytesIn, &v.BytesOut); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = new(Traffic)
		}
		out[id].add(v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
