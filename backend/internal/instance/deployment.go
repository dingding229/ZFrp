package instance

import (
	"context"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

type DeploymentState string

const (
	DeploymentPending   DeploymentState = "pending" // 等待下发或正在下发
	DeploymentSucceeded DeploymentState = "succeeded"
	DeploymentFailed    DeploymentState = "failed" // 含已恢复到上一份配置的
)

// DeploymentStatus 是实例最近一次下发的情况。
type DeploymentStatus struct {
	InstanceID string
	NodeID     string
	Name       string
	Kind       protocol.Kind
	State      DeploymentState
	// Revision 是对应的修订号。尚未生成修订（等待下发，或渲染失败、取不到安装包）时为将要使用的修订号，
	// 该修订还不存在，之后重试成功会使用同一个号。
	Revision int64
	// At 是得出结果的时间；进行中时为开始时间。同一实例的结果改变时，新结果的时间不早于旧结果。
	At time.Time
}

// LatestDeployments 返回每个现存实例最近一次下发的情况，含正在删除的。下发前就失败的也算失败，面板会继续重试。
func (m *Module) LatestDeployments(ctx context.Context) ([]DeploymentStatus, error) {
	rows, err := queryRows(ctx, m.DB, "ORDER BY i.id")
	if err != nil {
		return nil, err
	}
	out := make([]DeploymentStatus, len(rows))
	for i, r := range rows {
		out[i] = r.deployment()
	}
	return out, nil
}

func (r row) deployment() DeploymentStatus {
	d := DeploymentStatus{InstanceID: r.ID, NodeID: r.NodeID, Name: r.Name, Kind: r.Kind,
		State: DeploymentPending, Revision: r.last.Revision, At: r.last.CreatedAt}
	switch {
	case r.last.open():
	case r.requested && r.failed:
		d.State, d.Revision, d.At = DeploymentFailed, r.LatestRevision+1, r.resultAt
	case r.requested:
		d.Revision, d.At = r.LatestRevision+1, r.since
	case r.last.Status == revApplied:
		d.State, d.At = DeploymentSucceeded, r.last.EndedAt
		if r.resultAt.After(d.At) { // 失败的改动被撤回，重新确认了原有配置
			d.At = r.resultAt
		}
	case r.last.Status == revFailed, r.last.Status == revRolledBack:
		d.State, d.At = DeploymentFailed, r.last.EndedAt
	}
	return d
}
