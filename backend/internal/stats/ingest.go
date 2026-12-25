package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const maxProxies = 4096

var errRetiredStream = errors.New("stats: retired stream")

func validID(s string) bool { return len(s) > 0 && len(s) <= 128 }

func (m *Module) handleBatch(ctx context.Context, nodeID string, envelope protocol.Envelope) error {
	b, err := protocol.Decode[protocol.StatsBatch](envelope)
	if err != nil {
		return apierr.BadRequest("无效的流量样本")
	}
	if m.Streams == nil {
		return apierr.NotImplemented("stats.stream_binding")
	}
	return m.Streams.WithStream(ctx, nodeID, b.InstanceID, b.StreamID, func() error {
		return m.ingest(ctx, b, time.Now())
	})
}

// ingest requires an authenticated, current stream binding, held through commit.
func (m *Module) ingest(ctx context.Context, b protocol.StatsBatch, received time.Time) error {
	if !validID(b.InstanceID) || !validID(b.StreamID) || !validID(b.Epoch) || b.Sequence <= 0 || b.SampledAt.IsZero() || len(b.Proxies) > maxProxies {
		return apierr.BadRequest("无效的流量样本")
	}
	if _, err := time.Parse(time.DateOnly, b.ServerDay); err != nil {
		return apierr.BadRequest("无效的 frps 日期")
	}
	ids := make([]string, 0, len(b.Proxies))
	seen := make(map[string]bool, len(b.Proxies))
	for _, p := range b.Proxies {
		if !validID(p.Name) || p.TodayIn < 0 || p.TodayOut < 0 || p.CurrentConns < 0 || seen[p.Name] {
			return apierr.BadRequest("无效或重复的代理样本")
		}
		seen[p.Name] = true
		ids = append(ids, p.Name)
	}
	at := b.SampledAt
	if at.After(received.Add(10 * time.Minute)) {
		at = received
	}
	loc, cfg, err := m.policy(ctx)
	if err != nil {
		return err
	}
	refs, err := m.Tunnels.Lookup(ctx, ids)
	if err != nil {
		return err
	}
	presentJSON, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	h := hour(at)
	d := at.In(loc).Format(time.DateOnly)
	var changed bool
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var stream string
		var seq int64
		err := tx.QueryRowContext(ctx, `SELECT stream_id,last_sequence FROM traffic_streams WHERE frps_id=?`, b.InstanceID).Scan(&stream, &seq)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if stream == b.StreamID && b.Sequence <= seq {
			return nil
		}
		if stream != b.StreamID {
			var retired bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM traffic_retired_streams WHERE frps_id=? AND stream_id=?)`, b.InstanceID, b.StreamID).Scan(&retired); err != nil {
				return err
			}
			if retired {
				return errRetiredStream
			}
			if stream != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_retired_streams(frps_id,stream_id) VALUES (?,?)`, b.InstanceID, stream); err != nil {
					return err
				}
			}
		}
		for _, p := range b.Proxies {
			var old cursor
			err := tx.QueryRowContext(ctx, `SELECT epoch,server_day,last_in,last_out,node_id,present FROM traffic_cursors WHERE frps_id=? AND proxy_name=?`, b.InstanceID, p.Name).Scan(&old.epoch, &old.day, &old.in, &old.out, &old.node, &old.present)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			ref, known := refs[p.Name]
			owner := old.node
			if known {
				if ref.FrpsID != b.InstanceID {
					continue
				}
				owner = ref.NodeID
			}
			if owner == "" {
				continue
			} // unrelated frp proxies are not ZFrp tunnels
			delta := old.delta(b, p)
			if _, err := tx.ExecContext(ctx, `INSERT INTO traffic_cursors(frps_id,proxy_name,epoch,server_day,last_in,last_out,sampled_at,node_id,present,received_at)
    VALUES (?,?,?,?,?,?,?,?,1,?) ON CONFLICT(frps_id,proxy_name) DO UPDATE SET epoch=excluded.epoch,server_day=excluded.server_day,
    last_in=excluded.last_in,last_out=excluded.last_out,sampled_at=excluded.sampled_at,node_id=excluded.node_id,present=1,received_at=excluded.received_at`,
				b.InstanceID, p.Name, b.Epoch, b.ServerDay, p.TodayIn, p.TodayOut, store.Millis(at), owner, store.Millis(received)); err != nil {
				return err
			}
			if !known && delta == (Traffic{}) {
				continue
			} // no new traffic from an already deleted tunnel
			if !h.Before(hourCutoff(received, cfg.HourlyStatsDays)) {
				if err := accumulate(ctx, tx, hourBuckets, store.Millis(h), b.InstanceID, owner, p, delta); err != nil {
					return err
				}
				changed = true
			}
			if d >= dayCutoff(received, loc, cfg.DailyStatsDays) {
				if err := accumulate(ctx, tx, dayBuckets, d, b.InstanceID, owner, p, delta); err != nil {
					return err
				}
				changed = true
			}
		}
		// The batch is a complete proxy snapshot. Missing is not a measured zero.
		// If frps drops a proxy's counters and it returns with higher counters, the
		// observed absence is still enough to know the previous baseline is invalid.
		if _, err := tx.ExecContext(ctx, `UPDATE traffic_cursors SET present=0 WHERE frps_id=? AND present=1
   AND proxy_name NOT IN (SELECT value FROM json_each(?))`, b.InstanceID, string(presentJSON)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO traffic_streams(frps_id,stream_id,last_sequence,updated_at) VALUES (?,?,?,?)
   ON CONFLICT(frps_id) DO UPDATE SET stream_id=excluded.stream_id,last_sequence=excluded.last_sequence,updated_at=excluded.updated_at`, b.InstanceID, b.StreamID, b.Sequence, store.Millis(received))
		return err
	})
	if err == nil && changed && m.Bus != nil {
		m.Bus.Publish(events.TrafficUpdated, b.InstanceID, nil)
	}
	return err
}

type cursor struct {
	epoch, day, node string
	in, out          int64
	present          bool
}

func (old cursor) delta(b protocol.StatsBatch, p protocol.ProxySample) Traffic {
	d := Traffic{BytesIn: p.TodayIn, BytesOut: p.TodayOut}
	if old.present && old.epoch == b.Epoch && old.day == b.ServerDay && p.TodayIn >= old.in && p.TodayOut >= old.out {
		d.BytesIn -= old.in
		d.BytesOut -= old.out
	}
	return d
}

func accumulate(ctx context.Context, q store.Querier, bt bucketTable, key any, frps, owner string, p protocol.ProxySample, d Traffic) error {
	// bt comes only from the two static table definitions, never from request text.
	_, err := q.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %[1]s(%[2]s,frps_id,node_id,tunnel_id,bytes_in,bytes_out,max_conns) VALUES (?,?,?,?,?,?,?)
  ON CONFLICT(%[2]s,frps_id,tunnel_id) DO UPDATE SET bytes_in=bytes_in+excluded.bytes_in,bytes_out=bytes_out+excluded.bytes_out,max_conns=MAX(max_conns,excluded.max_conns)`, bt.table, bt.key), key, frps, owner, p.Name, d.BytesIn, d.BytesOut, p.CurrentConns)
	return err
}
