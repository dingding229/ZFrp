// Package deps 提前锁定阶段 1 要用的第三方依赖，避免并行任务同时改 go.mod/go.sum。
// 某个依赖被业务代码真正引用后，即可从这里删除对应的空白导入。
package deps

import (
	_ "github.com/coder/websocket" // node、agent、realtime
	_ "golang.org/x/crypto/argon2" // auth、backup
)
