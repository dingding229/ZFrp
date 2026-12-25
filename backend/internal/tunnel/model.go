package tunnel

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"time"
)

type healthCheck struct {
	Type            string `json:"type"`
	TimeoutSeconds  *int   `json:"timeout_seconds,omitempty"`
	MaxFailed       *int   `json:"max_failed,omitempty"`
	IntervalSeconds *int   `json:"interval_seconds,omitempty"`
	Path            string `json:"path,omitempty"`
}
type pluginOptions struct {
	Type              string            `json:"type"`
	LocalAddr         string            `json:"local_addr,omitempty"`
	LocalPath         string            `json:"local_path,omitempty"`
	StripPrefix       string            `json:"strip_prefix,omitempty"`
	UnixPath          string            `json:"unix_path,omitempty"`
	Username          string            `json:"username,omitempty"`
	HostHeaderRewrite string            `json:"host_header_rewrite,omitempty"`
	RequestHeaders    map[string]string `json:"request_headers,omitempty"`
	EnableHTTP2       *bool             `json:"enable_http2,omitempty"`
	CRTPath           string            `json:"crt_path,omitempty"`
	KeyPath           string            `json:"key_path,omitempty"`
}
type options struct {
	UseEncryption        bool              `json:"use_encryption,omitempty"`
	UseCompression       bool              `json:"use_compression,omitempty"`
	BandwidthLimit       string            `json:"bandwidth_limit,omitempty"`
	BandwidthLimitMode   string            `json:"bandwidth_limit_mode,omitempty"`
	ProxyProtocolVersion string            `json:"proxy_protocol_version,omitempty"`
	HealthCheck          *healthCheck      `json:"health_check,omitempty"`
	Locations            []string          `json:"locations,omitempty"`
	HTTPUser             string            `json:"http_user,omitempty"`
	HostHeaderRewrite    string            `json:"host_header_rewrite,omitempty"`
	RequestHeaders       map[string]string `json:"request_headers,omitempty"`
	ResponseHeaders      map[string]string `json:"response_headers,omitempty"`
	RouteByHTTPUser      string            `json:"route_by_http_user,omitempty"`
	Plugin               *pluginOptions    `json:"plugin,omitempty"`
}
type secrets struct {
	SecretKey      string `json:"secret_key,omitempty"`
	HTTPPassword   string `json:"http_password,omitempty"`
	LBGroupKey     string `json:"lb_group_key,omitempty"`
	PluginPassword string `json:"plugin_password,omitempty"`
}

func (s secrets) names() []string {
	out := []string{}
	for _, v := range []struct{ name, value string }{
		{"secret_key", s.SecretKey}, {"http_password", s.HTTPPassword}, {"lb_group_key", s.LBGroupKey}, {"plugin_password", s.PluginPassword},
	} {
		if v.value != "" {
			out = append(out, v.name)
		}
	}
	return out
}

type fields struct {
	Name          string   `json:"name"`
	Enabled       bool     `json:"enabled"`
	LocalIP       string   `json:"local_ip"`
	LocalPort     *int     `json:"local_port"`
	RemotePort    *int     `json:"remote_port"`
	CustomDomains []string `json:"custom_domains"`
	Subdomain     *string  `json:"subdomain"`
	LBGroup       string   `json:"lb_group"`
	Remark        string   `json:"remark"`
	Options       options  `json:"options"`
}
type tunnelInput struct {
	fields
	FrpcID  string  `json:"frpc_id"`
	Type    string  `json:"type"`
	Secrets secrets `json:"secrets"`
}

// fieldPatch distinguishes omission from explicit null on nullable fields, and
// rejects null on the other fields instead of silently ignoring it.
type fieldPatch[T any] struct {
	set   bool
	value T
}

func (p *fieldPatch[T]) UnmarshalJSON(b []byte) error {
	p.set = true
	if bytes.Equal(b, []byte("null")) {
		switch any(p.value).(type) {
		case *int, *string:
		default:
			return invalid("body", "仅可对可空字段使用 null")
		}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(&p.value)
}
func (p fieldPatch[T]) apply(v *T) bool {
	if p.set {
		*v = p.value
	}
	return p.set
}

type secretPatch struct {
	SecretKey      fieldPatch[string] `json:"secret_key"`
	HTTPPassword   fieldPatch[string] `json:"http_password"`
	LBGroupKey     fieldPatch[string] `json:"lb_group_key"`
	PluginPassword fieldPatch[string] `json:"plugin_password"`
}
type tunnelPatch struct {
	Name          fieldPatch[string]      `json:"name"`
	Enabled       fieldPatch[bool]        `json:"enabled"`
	LocalIP       fieldPatch[string]      `json:"local_ip"`
	LocalPort     fieldPatch[*int]        `json:"local_port"`
	RemotePort    fieldPatch[*int]        `json:"remote_port"`
	CustomDomains fieldPatch[[]string]    `json:"custom_domains"`
	Subdomain     fieldPatch[*string]     `json:"subdomain"`
	LBGroup       fieldPatch[string]      `json:"lb_group"`
	Remark        fieldPatch[string]      `json:"remark"`
	Options       fieldPatch[options]     `json:"options"`
	Secrets       fieldPatch[secretPatch] `json:"secrets"`
}

func (p tunnelPatch) apply(t *tunnelRow) bool {
	changed := false
	for _, v := range []bool{p.Name.apply(&t.Name), p.Enabled.apply(&t.Enabled), p.LocalIP.apply(&t.LocalIP), p.LocalPort.apply(&t.LocalPort), p.RemotePort.apply(&t.RemotePort), p.CustomDomains.apply(&t.CustomDomains), p.Subdomain.apply(&t.Subdomain), p.LBGroup.apply(&t.LBGroup), p.Remark.apply(&t.Remark), p.Options.apply(&t.Options), p.Secrets.value.SecretKey.apply(&t.Secrets.SecretKey), p.Secrets.value.HTTPPassword.apply(&t.Secrets.HTTPPassword), p.Secrets.value.LBGroupKey.apply(&t.Secrets.LBGroupKey), p.Secrets.value.PluginPassword.apply(&t.Secrets.PluginPassword)} {
		changed = changed || v
	}
	return changed || p.Secrets.set
}

type tunnelRow struct {
	ID, FrpcID, FrpsID, Type string
	fields
	Secrets              secrets
	sealed               []byte
	Status, StatusError  string
	CreatedAt, UpdatedAt int64
}
type synchronization struct {
	Status          string `json:"status"`
	LatestRevision  int64  `json:"latest_revision"`
	AppliedRevision int64  `json:"applied_revision"`
	Error           string `json:"error,omitempty"`
}
type trafficAmount struct {
	In  int64 `json:"bytes_in"`
	Out int64 `json:"bytes_out"`
}
type pluginView struct {
	pluginOptions
	RequestHeaderNames []string `json:"request_header_names,omitempty"`
}
type optionsView struct {
	options
	Plugin              *pluginView `json:"plugin,omitempty"`
	RequestHeaderNames  []string    `json:"request_header_names,omitempty"`
	ResponseHeaderNames []string    `json:"response_header_names,omitempty"`
}

func safeOptions(o options) optionsView {
	v := optionsView{RequestHeaderNames: slices.Sorted(maps.Keys(o.RequestHeaders)), ResponseHeaderNames: slices.Sorted(maps.Keys(o.ResponseHeaders))}
	o.RequestHeaders = nil
	o.ResponseHeaders = nil
	if o.Plugin != nil {
		copy := *o.Plugin
		names := slices.Sorted(maps.Keys(copy.RequestHeaders))
		copy.RequestHeaders = nil
		v.Plugin = &pluginView{pluginOptions: copy, RequestHeaderNames: names}
		o.Plugin = nil
	}
	v.options = o
	return v
}

type tunnelView struct {
	fields
	Options         optionsView     `json:"options"`
	ID              string          `json:"id"`
	FrpcID          string          `json:"frpc_id"`
	FrpsID          string          `json:"frps_id"`
	NodeID          string          `json:"node_id"`
	FrpcName        string          `json:"frpc_name"`
	FrpsName        string          `json:"frps_name"`
	NodeName        string          `json:"node_name"`
	Type            string          `json:"type"`
	SecretsSet      []string        `json:"secrets_set"`
	AccessAddresses []string        `json:"access_addresses"`
	Status          string          `json:"status"`
	StatusError     string          `json:"status_error"`
	Sync            synchronization `json:"sync"`
	TrafficToday    *trafficAmount  `json:"traffic_today"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

type visitorOptions struct {
	UseEncryption    bool   `json:"use_encryption,omitempty"`
	UseCompression   bool   `json:"use_compression,omitempty"`
	Protocol         string `json:"protocol,omitempty"`
	KeepTunnelOpen   *bool  `json:"keep_tunnel_open,omitempty"`
	MaxRetriesAnHour *int   `json:"max_retries_an_hour,omitempty"`
	MinRetryInterval *int   `json:"min_retry_interval,omitempty"`
}
type visitorFields struct {
	Name     string         `json:"name"`
	Enabled  bool           `json:"enabled"`
	BindAddr string         `json:"bind_addr"`
	BindPort int            `json:"bind_port"`
	Options  visitorOptions `json:"options"`
}
type visitorInput struct {
	visitorFields
	FrpcID   string `json:"frpc_id"`
	TunnelID string `json:"tunnel_id"`
}
type visitorPatch struct {
	Name     fieldPatch[string]         `json:"name"`
	Enabled  fieldPatch[bool]           `json:"enabled"`
	BindAddr fieldPatch[string]         `json:"bind_addr"`
	BindPort fieldPatch[int]            `json:"bind_port"`
	Options  fieldPatch[visitorOptions] `json:"options"`
}

func (p visitorPatch) apply(v *visitorRow) bool {
	changed := false
	for _, v := range []bool{p.Name.apply(&v.Name), p.Enabled.apply(&v.Enabled), p.BindAddr.apply(&v.BindAddr), p.BindPort.apply(&v.BindPort), p.Options.apply(&v.Options)} {
		changed = changed || v
	}
	return changed
}

type visitorRow struct {
	ID, FrpcID, FrpsID, TunnelID, Type, TunnelName string
	TargetEnabled                                  bool
	visitorFields
	CreatedAt, UpdatedAt int64
}
type visitorView struct {
	visitorFields
	ID         string          `json:"id"`
	FrpcID     string          `json:"frpc_id"`
	NodeID     string          `json:"node_id"`
	NodeName   string          `json:"node_name"`
	TunnelID   string          `json:"tunnel_id"`
	TunnelName string          `json:"tunnel_name"`
	Type       string          `json:"type"`
	Sync       synchronization `json:"sync"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
}
