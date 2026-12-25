package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
)

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      string              `json:"code"`
	Message   string              `json:"message"`
	Fields    []apierr.FieldError `json:"fields,omitempty"`
	RequestID string              `json:"request_id"`
}

// Page 是列表接口的统一响应。
type Page[T any] struct {
	Items    []T `json:"items"`
	Page     int `json:"page"`
	PageSize int `json:"page_size"`
	Total    int `json:"total"`
}

// PageQuery 是解析后的分页参数。
type PageQuery struct{ Page, Size int }

func (p PageQuery) Offset() int { return (p.Page - 1) * p.Size }

// ParsePage 解析 page 与 page_size，默认 1 与 20，每页最多 100。
func ParsePage(r *http.Request) (PageQuery, error) {
	p := PageQuery{Page: 1, Size: 20}
	for _, f := range []struct {
		name string
		dst  *int
		max  int
	}{{"page", &p.Page, 1_000_000}, {"page_size", &p.Size, 100}} {
		raw := r.URL.Query().Get(f.name)
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > f.max {
			return p, apierr.Validation(apierr.FieldError{Field: f.name, Code: "out_of_range", Message: "取值范围为 1 至 " + strconv.Itoa(f.max)})
		}
		*f.dst = n
	}
	return p, nil
}

func WriteJSON(w http.ResponseWriter, status int, v any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(v)
}

// ReadJSON 解析请求体，拒绝未知字段与多余内容。
func ReadJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if err == nil {
		if _, extra := dec.Token(); extra != io.EOF {
			err = errors.New("请求体包含多余内容")
		}
	}
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return apierr.New(http.StatusRequestEntityTooLarge, "payload_too_large", "请求内容过大")
	}
	return apierr.BadRequest("请求体不是有效的 JSON").WithCause(err)
}

func (s *server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	e := apierr.From(err)
	if e.Status >= 500 && e.Status != http.StatusNotImplemented {
		s.Log.ErrorContext(r.Context(), "请求失败", "request_id", RequestID(r.Context()), "path", r.URL.Path, "error", e.Error())
	}
	_ = WriteJSON(w, e.Status, errorBody{errorDetail{e.Code, e.Message, e.Fields, RequestID(r.Context())}})
}
