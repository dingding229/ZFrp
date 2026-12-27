package instance

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/events"
)

type applyStage struct {
	nodeID, commandID, stage string
	revision                 int64
	at                       time.Time
}

func stageRank(s string) int {
	switch s {
	case "downloading":
		return 1
	case "verifying":
		return 2
	case "switching":
		return 3
	case "checking":
		return 4
	default:
		return 0
	}
}

// onProgress 与 onConnect 在同一节点的网关锁内执行。重连清掉内存阶段，允许同一命令从头执行。
func (m *Module) onProgress(ctx context.Context, nodeID string, e protocol.Envelope) error {
	if e.ReplyTo == "" {
		return nil
	}
	return m.update(ctx, func(tx *sql.Tx, c *change) error {
		r, ok, err := m.byCommand(ctx, tx, nodeID, e.ReplyTo)
		if err != nil || !ok || r.Deleting || !r.last.open() || r.last.CommandID != e.ReplyTo {
			return err
		}
		var commandType protocol.Type
		err = tx.QueryRowContext(ctx, `SELECT type FROM node_commands
			WHERE id = ? AND node_id = ? AND status IN ('pending', 'sent')`, e.ReplyTo, nodeID).Scan(&commandType)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if commandType == protocol.TypeInstanceUpgrade {
			// Keep the old Sync status transition for upgrades; the release module
			// owns their actual progress, and these Sync fields are for apply only.
			return m.setRevision(ctx, tx, c, r, revApplying, "", "")
		}
		if commandType != protocol.TypeInstanceApply {
			return nil
		}
		p, err := protocol.Decode[protocol.Progress](e)
		if err != nil || stageRank(p.Stage) == 0 {
			return nil
		}
		if r.last.Status == revPending {
			if err := m.setRevision(ctx, tx, c, r, revApplying, "", ""); err != nil {
				return err
			}
		}
		c.stageID = r.ID
		c.stage = applyStage{nodeID: nodeID, commandID: e.ReplyTo, stage: p.Stage, revision: r.last.Revision, at: time.Now().UTC()}
		return nil
	})
}

func (m *Module) rememberStage(ctx context.Context, id string, next applyStage) bool {
	m.stageMu.Lock()
	defer m.stageMu.Unlock()
	// A disconnect or credential revocation may have already invalidated this
	// callback after its SQL transaction committed. Do not restore a cleared entry.
	if ctx.Err() != nil {
		return false
	}
	old := m.stages[id]
	if old.revision > next.revision || (old.commandID == next.commandID && stageRank(old.stage) >= stageRank(next.stage)) {
		return false
	}
	m.stages[id] = next
	return true
}

func (m *Module) clearStagesOnConnect(nodeID string) {
	var changed []string
	m.stageMu.Lock()
	for id, p := range m.stages {
		if p.nodeID == nodeID {
			delete(m.stages, id)
			changed = append(changed, id)
		}
	}
	m.stageMu.Unlock()
	for _, id := range changed {
		m.Bus.Publish(events.InstanceChanged, id, nil)
	}
}

func (m *Module) forgetStage(id string, revision int64) {
	m.stageMu.Lock()
	defer m.stageMu.Unlock()
	if m.stages[id].revision <= revision {
		delete(m.stages, id)
	}
}

func (m *Module) forgetRemovedStage(id string) {
	m.stageMu.Lock()
	defer m.stageMu.Unlock()
	delete(m.stages, id)
}

func (m *Module) withStage(r row) Instance {
	if r.Sync.Status == "applying" && !r.Deleting {
		m.stageMu.RLock()
		p, ok := m.stages[r.ID]
		m.stageMu.RUnlock()
		if ok && p.revision == r.LatestRevision && p.commandID == r.last.CommandID {
			r.Sync.Stage, r.Sync.StageAt = p.stage, &p.at
		}
	}
	return r.Instance
}
