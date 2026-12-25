package instance

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// View 与 openapi 中的 Instance 对应，frps、frpc 的响应中也使用。
type View struct {
	ID             string                `json:"id"`
	NodeID         string                `json:"node_id"`
	NodeName       string                `json:"node_name"`
	Kind           protocol.Kind         `json:"kind"`
	Name           string                `json:"name"`
	DesiredState   protocol.DesiredState `json:"desired_state"`
	State          string                `json:"state"`
	DesiredVersion string                `json:"desired_version"`
	Version        string                `json:"version"`
	Sync           Sync                  `json:"sync"`
	LastError      string                `json:"last_error"`
	Deleting       bool                  `json:"deleting"`
	StatusAt       *time.Time            `json:"status_at"`
}

// View 生成响应。节点离线时实际状态未知。
func (m *Module) View(i Instance) View {
	v := View{ID: i.ID, NodeID: i.NodeID, NodeName: i.NodeName, Kind: i.Kind, Name: i.Name, DesiredState: i.DesiredState,
		State: i.ActualState, DesiredVersion: i.DesiredVersion, Version: i.ActualVersion, Sync: i.Sync,
		LastError: i.LastError, Deleting: i.Deleting, StatusAt: i.StatusAt}
	if !m.Gateway.Online(i.NodeID) {
		v.State = "unknown"
	}
	return v
}

func (m *Module) handleList(w http.ResponseWriter, r *http.Request) error {
	list, err := m.List(r.Context())
	if err != nil {
		return err
	}
	q := r.URL.Query()
	items := []View{}
	for _, i := range list {
		if (q.Get("node_id") == "" || q.Get("node_id") == i.NodeID) && (q.Get("kind") == "" || q.Get("kind") == string(i.Kind)) {
			items = append(items, m.View(i))
		}
	}
	return httpapi.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (m *Module) handleGet(w http.ResponseWriter, r *http.Request) error {
	i, err := m.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, m.View(i))
}

func (m *Module) handleControl(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Action protocol.ControlAction `json:"action"`
	}
	if err := httpapi.ReadJSON(r, &in); err != nil {
		return err
	}
	desired := protocol.DesiredRunning
	switch in.Action {
	case protocol.ActionStart, protocol.ActionRestart:
	case protocol.ActionStop:
		desired = protocol.DesiredStopped
	default:
		return apierr.Validation(apierr.FieldError{Field: "action", Code: "invalid", Message: "只能为 start、stop 或 restart"})
	}
	ctx, id := r.Context(), r.PathValue("id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		i, err := getRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if i.Deleting {
			return apierr.Conflict("deleting", "实例正在删除")
		}
		online := m.Gateway.Online(i.NodeID)
		if in.Action == protocol.ActionRestart {
			if !online {
				return apierr.Conflict("node_offline", "节点离线")
			}
			if i.AppliedRevision == 0 {
				return apierr.Conflict("not_deployed", "实例还没有生效的配置")
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE instances SET desired_state = ?, updated_at = ? WHERE id = ?`, desired, store.Millis(time.Now()), id); err != nil {
			return err
		}
		switch {
		case !online || (i.AppliedRevision == 0 && !i.last.open()):
			// 离线时由重连后的对账纠正；还没有配置时，下发会带上期望状态。
		case in.Action == protocol.ActionRestart:
			_, err = m.Gateway.Enqueue(ctx, tx, i.NodeID, protocol.TypeInstanceControl, protocol.InstanceControl{InstanceID: id, Action: in.Action})
		default:
			err = m.sendDesired(ctx, tx, i.NodeID, id, desired)
		}
		if err != nil {
			return err
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "instance." + string(in.Action), TargetType: "instance", TargetID: id})
	})
	if err != nil {
		return err
	}
	m.Bus.Publish(events.InstanceChanged, id, nil)
	w.WriteHeader(http.StatusAccepted)
	return nil
}

func (m *Module) handleRedeploy(w http.ResponseWriter, r *http.Request) error {
	ctx, id := r.Context(), r.PathValue("id")
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := m.RequestDeploy(ctx, tx, id, reasonRedeploy); err != nil {
			return err
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: reasonRedeploy, TargetType: "instance", TargetID: id})
	})
	if err != nil {
		return err
	}
	m.Bus.Publish(events.InstanceChanged, id, nil)
	w.WriteHeader(http.StatusAccepted)
	return nil
}

type revisionView struct {
	Revision     int64      `json:"revision"`
	Status       string     `json:"status"`
	Reason       string     `json:"reason"`
	FRPVersion   string     `json:"frp_version"`
	ErrorCode    string     `json:"error_code,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	FinishedAt   *time.Time `json:"finished_at"`
	Config       *string    `json:"config,omitempty"` // 仅详情
}

const revisionColumns = `revision, status, reason, frp_version, error_code, error_message, created_at, finished_at`

func scanRevision(scan func(...any) error, extra ...any) (revisionView, error) {
	var v revisionView
	var created int64
	var finished sql.NullInt64
	err := scan(append([]any{&v.Revision, &v.Status, &v.Reason, &v.FRPVersion, &v.ErrorCode, &v.ErrorMessage, &created, &finished}, extra...)...)
	v.CreatedAt = store.FromMillis(created)
	if finished.Valid {
		t := store.FromMillis(finished.Int64)
		v.FinishedAt = &t
	}
	return v, err
}

func (m *Module) handleRevisions(w http.ResponseWriter, r *http.Request) error {
	page, err := httpapi.ParsePage(r)
	if err != nil {
		return err
	}
	ctx, id := r.Context(), r.PathValue("id")
	if _, err := getRow(ctx, m.DB, id); err != nil {
		return err
	}
	out := httpapi.Page[revisionView]{Items: []revisionView{}, Page: page.Page, PageSize: page.Size}
	if err := m.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM config_revisions WHERE instance_id = ?`, id).Scan(&out.Total); err != nil {
		return err
	}
	rows, err := m.DB.QueryContext(ctx, `SELECT `+revisionColumns+` FROM config_revisions WHERE instance_id = ? ORDER BY revision DESC LIMIT ? OFFSET ?`,
		id, page.Size, page.Offset())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		v, err := scanRevision(rows.Scan)
		if err != nil {
			return err
		}
		out.Items = append(out.Items, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, out)
}

func (m *Module) handleRevision(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	rev, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	if err != nil {
		return apierr.NotFound("修订")
	}
	var sealed []byte
	v, err := scanRevision(m.DB.QueryRowContext(r.Context(), `SELECT `+revisionColumns+`, content_enc FROM config_revisions WHERE instance_id = ? AND revision = ?`, id, rev).Scan, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return apierr.NotFound("修订")
	}
	if err != nil {
		return err
	}
	raw, err := m.Secrets.Open(contentContext(id, rev), sealed)
	if err != nil {
		return err
	}
	var c content
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	config, err := maskConfig(c.Config)
	if err != nil {
		return err
	}
	v.Config = &config
	return httpapi.WriteJSON(w, http.StatusOK, v)
}

const masked = "******"

var secretField = regexp.MustCompile(`(?i)(token|password|secret|groupkey)`)

// maskConfig 格式化配置并隐藏敏感值。请求头、响应头的值可能是凭证，一律隐藏。
func maskConfig(raw string) (string, error) {
	var cfg any
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(mask(cfg, false), "", "  ")
	return string(out), err
}

func mask(v any, hide bool) any {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			v[k] = mask(x, hide || secretField.MatchString(k) || k == "requestHeaders" || k == "responseHeaders")
		}
	case []any:
		for i, x := range v {
			v[i] = mask(x, hide)
		}
	case string:
		if hide && v != "" {
			return masked
		}
	}
	return v
}
