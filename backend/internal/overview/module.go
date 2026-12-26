// Package overview 汇总各模块数据供总览页使用。只读，没有数据表。
package overview

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/alert"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/instance"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/stats"
	"github.com/dingding229/ZFrp/backend/internal/tunnel"
	"github.com/dingding229/ZFrp/backend/internal/version"
)

type LocationSource interface {
	Location(context.Context) (*time.Location, error)
}
type SchemaSource interface {
	SchemaVersion(context.Context) (int, error)
}

// Event is the public node event projection, without raw agent payloads. The
// app wires the node module through a narrow adapter that returns this type.
type Event struct {
	ID         string              `json:"id"`
	NodeID     string              `json:"node_id"`
	NodeName   string              `json:"node_name"`
	InstanceID *string             `json:"instance_id"`
	Level      protocol.EventLevel `json:"level"`
	Type       string              `json:"type"`
	Message    string              `json:"message"`
	OccurredAt time.Time           `json:"occurred_at"`
}
type Deps struct {
	Log       *slog.Logger
	Nodes     node.Service
	Instances instance.Service
	Tunnels   tunnel.Service
	Stats     stats.Service
	Alerts    alert.Service
	Events    func(context.Context, int) ([]Event, error)
	Location  LocationSource
	Schema    SchemaSource
	StartedAt time.Time
}

type Module struct{ Deps }

func New(d Deps) *Module { return &Module{d} }

func (m *Module) Routes(r httpapi.Router) {
	r.Handle("GET /overview", httpapi.Admin, m.overview)
	r.Handle("GET /system/info", httpapi.Admin, m.systemInfo)
}

type nodeCounts struct {
	Total  int `json:"total"`
	Online int `json:"online"`
}
type instanceCounts struct {
	Total   int `json:"total"`
	Running int `json:"running"`
	Failed  int `json:"failed"`
}
type tunnelCounts struct {
	Total   int `json:"total"`
	Enabled int `json:"enabled"`
	Running int `json:"running"`
	Error   int `json:"error"`
}
type snapshot struct {
	Nodes        nodeCounts     `json:"nodes"`
	Frps         instanceCounts `json:"frps"`
	Frpc         instanceCounts `json:"frpc"`
	Tunnels      tunnelCounts   `json:"tunnels"`
	TrafficToday stats.Traffic  `json:"traffic_today"`
	FiringAlerts int            `json:"firing_alerts"`
	RecentEvents []Event        `json:"recent_events"`
}

func (m *Module) read(ctx context.Context, now time.Time) (snapshot, error) {
	var out snapshot
	if m.Nodes == nil || m.Instances == nil || m.Tunnels == nil || m.Stats == nil || m.Alerts == nil || m.Events == nil || m.Location == nil {
		return out, apierr.NotImplemented("overview.get")
	}
	loc, err := m.Location.Location(ctx)
	if err != nil {
		return out, err
	}
	if loc == nil {
		return out, apierr.NotImplemented("overview.time_zone")
	}
	day := now.In(loc)
	start := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc)
	// Adding a calendar day (rather than 24 hours) accounts for DST changes.
	out.TrafficToday, err = m.Stats.Total(ctx, stats.Scope{}, start, start.AddDate(0, 0, 1))
	if err != nil {
		return out, err
	}
	out.FiringAlerts, err = m.Alerts.FiringCount(ctx)
	if err != nil {
		return out, err
	}
	out.RecentEvents, err = m.Events(ctx, 10)
	if err != nil {
		return out, err
	}
	if out.RecentEvents == nil {
		out.RecentEvents = []Event{}
	}
	nodes, err := m.Nodes.List(ctx)
	if err != nil {
		return out, err
	}
	instances, err := m.Instances.List(ctx)
	if err != nil {
		return out, err
	}
	ts, err := m.Tunnels.List(ctx)
	if err != nil {
		return out, err
	}
	out.Nodes.Total = len(nodes)
	online := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		online[n.ID] = n.Online
		if n.Online {
			out.Nodes.Online++
		}
	}
	for _, i := range instances {
		var c *instanceCounts
		switch i.Kind {
		case protocol.KindFRPS:
			c = &out.Frps
		case protocol.KindFRPC:
			c = &out.Frpc
		default:
			continue
		}
		c.Total++
		// Runtime reports held from an offline node are not its current state.
		if !online[i.NodeID] {
			continue
		}
		switch i.ActualState {
		case string(protocol.StateRunning):
			c.Running++
		case string(protocol.StateFailed):
			c.Failed++
		}
	}
	out.Tunnels.Total = len(ts)
	for _, t := range ts {
		if !t.Enabled {
			continue
		}
		out.Tunnels.Enabled++
		switch t.RuntimeStatus {
		case "running":
			out.Tunnels.Running++
		case "error":
			out.Tunnels.Error++
		}
	}
	return out, nil
}
func (m *Module) overview(w http.ResponseWriter, r *http.Request) error {
	out, err := m.read(r.Context(), time.Now())
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}

type protocolRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}
type systemView struct {
	Version            string        `json:"version"`
	Commit             string        `json:"commit"`
	SchemaVersion      int           `json:"schema_version"`
	FrpBaselineVersion string        `json:"frp_baseline_version"`
	AgentProtocol      protocolRange `json:"agent_protocol"`
	StartedAt          time.Time     `json:"started_at"`
}

func (m *Module) systemInfo(w http.ResponseWriter, r *http.Request) error {
	if m.Schema == nil || m.StartedAt.IsZero() {
		return apierr.NotImplemented("overview.system_info")
	}
	schema, err := m.Schema.SchemaVersion(r.Context())
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, systemView{Version: version.Version, Commit: version.Commit, SchemaVersion: schema, FrpBaselineVersion: version.BaselineFRP, AgentProtocol: protocolRange{Min: protocol.MinVersion, Max: protocol.MaxVersion}, StartedAt: m.StartedAt.UTC()})
}
