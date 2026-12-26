package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// 以下为 frps、frpc 共用的输入处理。

// Optional 区分 PATCH 中“未出现”“为 null”和“有值”。
type Optional[T any] struct {
	Set  bool
	Null bool
	V    T
}

func (o *Optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Null = true
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b)) // 自定义解析不继承外层设置，需重新拒绝未知字段
	dec.DisallowUnknownFields()
	return dec.Decode(&o.V)
}

// Checker 收集字段错误。
type Checker struct{ Fields []apierr.FieldError }

func (c *Checker) Add(field, code, message string) {
	c.Fields = append(c.Fields, apierr.FieldError{Field: field, Code: code, Message: message})
}

// Require 在 ok 为假时记录错误。
func (c *Checker) Require(ok bool, field, message string) {
	if !ok {
		c.Add(field, "invalid", message)
	}
}

func (c *Checker) Err() error {
	if len(c.Fields) == 0 {
		return nil
	}
	return apierr.Validation(c.Fields...)
}

// Range 检查可省略的整数。
func (c *Checker) Range(field string, v *int, lo, hi int) {
	c.Require(v == nil || (*v >= lo && *v <= hi), field, "超出允许的范围")
}

func (c *Checker) LogOptions(level *string, days *int) {
	c.Require(level == nil || strings.Contains("|trace|debug|info|warn|error|", "|"+*level+"|"), "options.log_level", "无效的日志级别")
	c.Range("options.log_max_days", days, 1, 90)
}

func ValidName(s string) bool {
	n := utf8.RuneCountInString(s)
	return n >= 1 && n <= 64 && strings.TrimSpace(s) == s && !strings.ContainsFunc(s, unicode.IsControl)
}

var domainPattern = regexp.MustCompile(`^(?i)([a-z0-9]([a-z0-9_-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func ValidDomain(s string) bool { return len(s) <= 253 && domainPattern.MatchString(s) }

func ValidIP(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Zone() == ""
}

// ValidHost 接受域名或 IP，不含协议与端口。
func ValidHost(s string) bool { return ValidIP(s) || ValidDomain(s) }

// NodeFor 取得可以运行 kind 的节点。
func NodeFor(ctx context.Context, nodes node.TransactionalLookup, q store.Querier, id string, kind protocol.Kind) (node.Node, error) {
	n, err := nodes.GetInTx(ctx, q, id)
	if err != nil {
		if apierr.From(err).Status == http.StatusNotFound {
			return n, apierr.Validation(apierr.FieldError{Field: "node_id", Code: "not_found", Message: "节点不存在"})
		}
		return n, err
	}
	if n.Role != string(kind) && n.Role != "hybrid" {
		return n, apierr.Validation(apierr.FieldError{Field: "node_id", Code: "role_mismatch", Message: "该节点的用途不包含 " + string(kind)})
	}
	return n, nil
}
