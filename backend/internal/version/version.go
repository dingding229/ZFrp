// Package version 保存构建时注入的版本信息。
package version

// 由 -ldflags "-X ..." 注入。
var (
	Version = "dev"
	Commit  = "unknown"
)

// BaselineFRP 是本项目验证过的 frp 基准版本，不带 v 前缀。
const BaselineFRP = "0.72.1"
