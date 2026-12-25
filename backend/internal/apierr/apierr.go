// Package apierr 定义各模块共用的业务错误，由 httpapi 统一转换为响应。
package apierr

import (
	"errors"
	"fmt"
	"net/http"
)

// FieldError 指出某个输入字段的问题。
type FieldError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error 是可以安全展示给用户的错误。内部原因放在 cause，只写日志。
type Error struct {
	Status  int
	Code    string
	Message string
	Fields  []FieldError
	cause   error
}

func (e *Error) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.cause)
	}
	return e.Code + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.cause }

// WithCause 返回附带内部原因的副本。
func (e *Error) WithCause(err error) *Error {
	c := *e
	c.cause = err
	return &c
}

func New(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

func Validation(fields ...FieldError) *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: "validation_failed", Message: "输入有误", Fields: fields}
}

func BadRequest(message string) *Error { return New(http.StatusBadRequest, "bad_request", message) }
func Unauthorized() *Error             { return New(http.StatusUnauthorized, "unauthorized", "请先登录") }
func NotFound(what string) *Error {
	return New(http.StatusNotFound, "not_found", what+"不存在")
}
func Conflict(code, message string) *Error { return New(http.StatusConflict, code, message) }

// NotImplemented 用于尚未实现的占位接口。
func NotImplemented(feature string) *Error {
	return New(http.StatusNotImplemented, "not_implemented", "功能尚未实现："+feature)
}

// From 把任意错误转换为 *Error；未知错误统一为不含细节的 500。
func From(err error) *Error {
	if e, ok := errors.AsType[*Error](err); ok {
		return e
	}
	return New(http.StatusInternalServerError, "internal_error", "服务器内部错误").WithCause(err)
}
