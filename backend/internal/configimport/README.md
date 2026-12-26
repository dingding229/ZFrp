# 导入已有 frp 配置

管理员可通过 `POST /api/v1/config-import/preview` 粘贴文本或提交从文件读取的 UTF-8 文本。可选择 `format` 和 `kind` 处理无法自动识别的配置。预览检查所选设备及配置、展示可导入字段和诊断，不会保存任何更改。`index` 为原文中先代理、后访问端的零基索引。确认时把同一原文和最终选择提交给 `POST /api/v1/config-import/confirm`。frps 需填写 `public_host`，frpc 需明确传入 `tunnels` 数组（不导入条目可传空数组），并选择面板内 frps 或采用唯一匹配项。不能直接连接未纳管的 frps。

新实例一律为停止，代理与访问端的启用开关不变。先停止旧 frp，再手动启动新实例。面板为代理分配实际协议名称，不保留原 `user` 前缀；访问端按同台 frps 上唯一、类型一致的私有隧道名称重新绑定。已有 frps token 如符合面板规则（16–256 字符、无首尾空白或控制字符）会沿用；否则创建新 token，原 frpc 都需要更新。frpc 使用所选服务端的面板 token；预览和拒绝响应均不回显凭证。

## 兼容边界

纯数据解析，不调用 frp 的配置加载器。支持 TOML、YAML、JSON 和旧 INI；INI 只接受 `[common]` 加普通命名段内的字面量 `key=value`，不支持插值、模板、自定义范围段、继承或多文件语法。模板和 YAML 锚点、别名、合并键会被拒绝。`includes`、`tokenSource`、证书、外部插件等均不会被打开或执行，未迁移字段会列为需手动处理。插件代理和访问端不可直接导入；旧 frps INI 的 `[plugin.*]` HTTP 插件只列为不支持。输入最多 1 MiB；代理及访问端共最多 256 条。TOML 的键及表头合计最多 8192 个，结构节点最多 16384 个；超限时预览和确认均返回 422 并在 `error.issues` 中说明原因。服务端最多并行解析两份配置，排队时可以取消请求。v1 字段名不区分大小写，大小写不同的重复字段拒绝，`null` 视为未填写。

字段名与默认值核对基线：官方 [`v0.72.1/conf`](https://github.com/fatedier/frp/tree/v0.72.1/conf) 的 frps/frpc 完整示例、[`pkg/config/v1`](https://github.com/fatedier/frp/tree/v0.72.1/pkg/config/v1) 与 [`pkg/config/legacy`](https://github.com/fatedier/frp/tree/v0.72.1/pkg/config/legacy) 的类型定义，以及 [`pkg/config/load.go`](https://github.com/fatedier/frp/blob/v0.72.1/pkg/config/load.go) 的启用过滤。映射只包含面板现有支持字段，不尝试无损复刻任意 frp 设置。

预览需要核对候选配置之间的端口、域名、名称和依赖，使用与确认相同的 SQLite 事务内创建及校验逻辑，但必定回滚。短时间占用 SQLite 写锁；不登记下发、写审计、发布事件或增加修订号。确认重新解析和校验，写入成功的配置与审计在同一事务，提交后才唤醒下发与通知。SQLite 事务保证并发确认不会绕开冲突检查。
