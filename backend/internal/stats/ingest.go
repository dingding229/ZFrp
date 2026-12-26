package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

var errUnconfirmedStream = errors.New("stats: stream not confirmed by hello")

const maxProxies = 4096
const maxProxyDay int64 = 1 << 50 // bidirectional bytes per proxy/day

func withinBudget(in, out int64) bool { return in >= 0 && out >= 0 && in <= maxProxyDay-out }

func validID(s string) bool { return len(s) > 0 && len(s) <= 128 }

func (m *Module) handleBatch(ctx context.Context, nodeID string, envelope protocol.Envelope) error {
	return m.withConnection(ctx, nodeID, func() error {
		b, err := protocol.Decode[protocol.StatsBatch](envelope)
		if err != nil {
			m.warnStream(ctx, nodeID, "", "stats.invalid_batch", "已丢弃无效的流量样本")
			return nil
		}
		if err := m.readiness(); err != nil {
			return err
		}
		return m.ingest(ctx, nodeID, b, time.Now())
	})
}

// ingest must run under the authenticated connection guard through commit.
func (m *Module) ingest(ctx context.Context, nodeID string, b protocol.StatsBatch, received time.Time) error {
	if !validID(b.InstanceID) || !validID(b.StreamID) || !validID(b.Epoch) || b.Sequence <= 0 || b.SampledAt.IsZero() || len(b.Proxies) > maxProxies {
		m.warnStream(ctx, nodeID, "", "stats.invalid_batch", "已丢弃无效的流量样本")
		return nil
	}
	if _, err := time.Parse(time.DateOnly, b.ServerDay); err != nil {
		m.warnStream(ctx, nodeID, b.InstanceID, "stats.invalid_batch", "已丢弃日期无效的流量样本")
		return nil
	}
	ids := make([]string, 0, len(b.Proxies))
	seen := make(map[string]bool, len(b.Proxies))
	for _, p := range b.Proxies {
		if !validID(p.Name) || !withinBudget(p.TodayIn, p.TodayOut) || p.CurrentConns < 0 || seen[p.Name] {
			m.warnStream(ctx, nodeID, b.InstanceID, "stats.invalid_batch", "已丢弃包含无效、重复或超限代理计数的流量样本")
			return nil
		}
		seen[p.Name] = true
		ids = append(ids, p.Name)
	}
	at := b.SampledAt
	if at.After(received.Add(10 * time.Minute)) {
		at = received
	}
	presentJSON, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if err := m.retryHello(ctx, nodeID, b.InstanceID, b.StreamID); err != nil {
		return err
	}
	// These two module interfaces read through their own connections. Do
	// not wait for a second connection while holding SQLite's writer lock.
	// Metadata errors do not prevent deduplication or discarding a wrong stream.
	loc, cfg, policyErr := m.policy(ctx)
	refs, lookupErr := m.Tunnels.Lookup(ctx, ids)
	var changed, wrongStream, unowned, overflow, expired, possibleRollback bool
	err = m.DB.Tx(ctx, func(tx *sql.Tx) error {
		owned, err := m.ownsServer(ctx, tx, nodeID, b.InstanceID)
		if err != nil {
			return err
		}
		if !owned {
			unowned = true
			return nil
		}
		var stream string
		var seq int64
		var lastAt sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT stream_id,last_sequence,last_sampled_at FROM traffic_streams WHERE frps_id=? AND retired_at IS NULL`, b.InstanceID).Scan(&stream, &seq, &lastAt)
		if errors.Is(err, sql.ErrNoRows) {
			// A frps created on an already connected node has never announced a
			// stream. A sample can initialize it, but can never replace any stream.
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM traffic_streams WHERE frps_id=?)`, b.InstanceID).Scan(&exists); err != nil {
				return err
			}
			if exists {
				wrongStream, err = retiredStream(ctx, tx, b.InstanceID, b.StreamID)
				return err
			}
			if err := insertStream(ctx, tx, b.InstanceID, b.StreamID, received); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if stream != b.StreamID {
			wrongStream, err = retiredStream(ctx, tx, b.InstanceID, b.StreamID)
			return err
		} else if b.Sequence <= seq {
			possibleRollback = b.Sequence < seq && lastAt.Valid && at.After(store.FromMillis(lastAt.Int64).Add(time.Minute))
			return nil
		}

		if err := errors.Join(policyErr, lookupErr); err != nil {
			return err
		}
		h, d := hour(at), at.In(loc).Format(time.DateOnly)
		keepHour := !h.Before(hourCutoff(received, cfg.HourlyStatsDays))
		keepDay := d >= dayCutoff(received, loc, cfg.DailyStatsDays)
		expired = !keepHour && !keepDay
	proxies:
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
			// Check both buckets before either write. Quarantine only the
			// offending delta; the advanced cursor prevents replaying it later.
			for _, bucket := range []struct {
				enabled bool
				table   bucketTable
				key     any
			}{{keepDay, dayBuckets, d}, {keepHour, hourBuckets, store.Millis(h)}} {
				if !bucket.enabled {
					continue
				}
				fits, err := fitsBucket(ctx, tx, bucket.table, bucket.key, b.InstanceID, p.Name, delta)
				if err != nil {
					return err
				}
				if !fits {
					overflow = true
					continue proxies
				}
			}
			if keepHour {
				if err := accumulate(ctx, tx, hourBuckets, store.Millis(h), b.InstanceID, owner, p, delta); err != nil {
					return err
				}
				changed = true
			}
			if keepDay {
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
		_, err = tx.ExecContext(ctx, `UPDATE traffic_streams SET last_sequence=?,updated_at=?,last_sampled_at=MAX(COALESCE(last_sampled_at,?),?) WHERE frps_id=? AND stream_id=? AND retired_at IS NULL`,
			b.Sequence, store.Millis(received), store.Millis(at), store.Millis(at), b.InstanceID, b.StreamID)
		return err
	})
	if err == nil {
		if unowned {
			m.warnUnownedBatch(ctx, nodeID, b.InstanceID)
		}
		for _, w := range []struct {
			warn          bool
			kind, message string
		}{
			{wrongStream, "stats.stream_mismatch", "已忽略非当前流的流量样本"},
			{overflow, "stats.bucket_limit", "已丢弃超过流量桶上限的代理增量"},
			{expired, "stats.expired_batch", "样本时间早于保留期，未计入汇总"},
			{possibleRollback, "stats.sequence_rollback", "收到较新的采样时间和较旧的序号；请检查 agent 是否恢复了旧状态"},
		} {
			if w.warn {
				m.warnStream(ctx, nodeID, b.InstanceID, w.kind, w.message)
			}
		}
		if changed && m.Bus != nil {
			m.Bus.Publish(events.TrafficUpdated, b.InstanceID, nil)
		}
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

func fitsBucket(ctx context.Context, q store.Querier, bt bucketTable, key any, frps, proxy string, d Traffic) (bool, error) {
	var in, out int64
	err := q.QueryRowContext(ctx, fmt.Sprintf(`SELECT bytes_in,bytes_out FROM %s WHERE %s=? AND frps_id=? AND tunnel_id=?`, bt.table, bt.key), key, frps, proxy).Scan(&in, &out)
	if errors.Is(err, sql.ErrNoRows) {
		return withinBudget(d.BytesIn, d.BytesOut), nil
	}
	if err != nil {
		return false, err
	}
	return withinBudget(in, out) && withinBudget(d.BytesIn, d.BytesOut) && in+out <= maxProxyDay-d.BytesIn-d.BytesOut, nil
}

// Only a known retired stream is permanently rejectable. An unknown one may
// have been announced in a hello whose reconciliation has not yet committed.
func retiredStream(ctx context.Context, q store.Querier, frps, stream string) (bool, error) {
	var retired bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM traffic_streams WHERE frps_id=? AND stream_id=? AND retired_at IS NOT NULL)`, frps, stream).Scan(&retired)
	if err != nil {
		return false, err
	}
	if !retired {
		return false, errUnconfirmedStream
	}
	return true, nil
}
