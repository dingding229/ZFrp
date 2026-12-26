# 阶段一 API 成功路径覆盖

产品 `d3f1553`；`api-success` 在正式镜像与真实 agent 上运行退出码 0，输出下表标记的真实成功状态。其余条目引用 `backend-all` 预编译模块 HTTP/真实程序测试或 `browser-offline`；这些套件均实测通过。路径取自 `api/openapi.yaml`，不把不存在资源的 404 当成成功。

| 方法 | 路径（均位于 `/api/v1`） | 成功证据与层级 |
|---|---|---|
| GET | `/auth/setup` | 200；`api-success`（真实面板/agent） |
| POST | `/auth/setup` | 201；`agents.py setup`（真实面板） |
| POST | `/auth/login` | 200；`api_success.py` 的 `login()`（真实面板） |
| POST | `/auth/logout` | 204；`api-success`（真实面板/agent） |
| GET | `/auth/me` | 200；`api-success`（真实面板/agent） |
| POST | `/auth/password` | 204；`auth.TestPasswordChangeRevokesOthersAndRequiresOldPassword`（模块 HTTP） |
| GET | `/auth/sessions` | 200；`api-success`（真实面板/agent） |
| DELETE | `/auth/sessions` | 204；`api-success`（真实面板/agent） |
| DELETE | `/auth/sessions/{id}` | 204；`api-success`（真实面板/agent） |
| POST | `/auth/totp/setup` | 200；`auth.TestTOTPAndRecoverySingleUseWithEncryptedStorage`（模块 HTTP） |
| POST | `/auth/totp/enable` | 200；同上（模块 HTTP） |
| POST | `/auth/totp/disable` | 204；同上（模块 HTTP） |
| GET | `/audit-logs` | 200；`api-success`（真实面板/agent） |
| GET | `/settings` | 200；`api-success`（真实面板/agent） |
| PATCH | `/settings` | 200；`api-success`（真实面板/agent） |
| GET | `/overview` | 阶段三待完成，实测 501；阶段三必须重测 200 |
| GET | `/system/info` | 阶段三待完成，实测 501；阶段三必须重测 200 |
| GET | `/nodes` | 200；`api-success`（真实面板/agent） |
| GET | `/nodes/{id}` | 200；`api-success`（真实面板/agent） |
| PATCH | `/nodes/{id}` | 200；`api-success`（真实面板/agent） |
| DELETE | `/nodes/{id}` | 204；`browser-offline`（真实面板，1440/360） |
| POST | `/nodes/{id}/credential/revoke` | 204；`instance.TestE2EO2`（真实程序） |
| POST | `/nodes/{id}/credential/rotate` | 202；`node.TestRotateRejects`（`d3f1553` 模块 HTTP）；`agents.py rotate`（`29fc4c8` 真实面板/agent） |
| GET | `/nodes/{id}/orphans` | 200；`api-success`（真实面板/agent） |
| DELETE | `/nodes/{id}/orphans/{instance_id}` | 202；`instance.TestE2EHybridDetach`（真实程序） |
| POST | `/nodes/{id}/detach` | 204；`instance.TestE2EHybridDetach`（真实程序） |
| GET | `/enrollments` | 200；`api-success`（真实面板/agent） |
| POST | `/enrollments` | 201；`api-success`（真实面板/agent） |
| DELETE | `/enrollments/{id}` | 204；`api-success`（真实面板/agent） |
| GET | `/events` | 200；`api-success`（真实面板/agent） |
| POST | `/agent/enroll` | 200；`agents` 真实 agent 注册 |
| GET | `/agent/ws` | 101；`agents` / `combo` 实际握手并交换消息 |
| GET | `/agent/install.sh` | 200；`api-success`（真实面板/agent） |
| GET | `/agent/download/{os}/{arch}` | 200；`api-success`（真实面板/agent） |
| GET | `/instances` | 200；`api-success`（真实面板/agent） |
| GET | `/instances/{id}` | 200；`api-success`（真实面板/agent） |
| POST | `/instances/{id}/control` | 202；`api-success`（真实面板/agent） |
| POST | `/instances/{id}/redeploy` | 202；`api-success`（真实面板/agent） |
| GET | `/instances/{id}/revisions` | 200；`api-success`（真实面板/agent） |
| GET | `/instances/{id}/revisions/{revision}` | 200；`api-success`（真实面板/agent） |
| GET | `/instances/{id}/logs` | 阶段二 O3 日志接口，不属阶段一；后续验证 200 |
| GET | `/frps` | 200；`api-success`（真实面板/agent） |
| POST | `/frps` | 201；`api-success`（真实面板/agent） |
| GET | `/frps/{id}` | 200；`api-success`（真实面板/agent） |
| PATCH | `/frps/{id}` | 200；`api-success`（真实面板/agent） |
| DELETE | `/frps/{id}` | 202；`api-success`（真实面板/agent） |
| POST | `/frps/{id}/rotate-token` | 202；`api-success`（真实面板/agent） |
| GET | `/frpc` | 200；`api-success`（真实面板/agent） |
| POST | `/frpc` | 201；`api-success`（真实面板/agent） |
| GET | `/frpc/{id}` | 200；`api-success`（真实面板/agent） |
| PATCH | `/frpc/{id}` | 200；`api-success`（真实面板/agent） |
| DELETE | `/frpc/{id}` | 202；`api-success`（真实面板/agent） |
| GET | `/tunnels` | 200；`api-success`（真实面板/agent） |
| POST | `/tunnels` | 201；`api-success`（真实面板/agent） |
| POST | `/tunnels/check` | 200；`api-success`（真实面板/agent） |
| POST | `/tunnels/batch` | 200；`api-success`（真实面板/agent） |
| GET | `/tunnels/{id}` | 200；`api-success`（真实面板/agent） |
| PATCH | `/tunnels/{id}` | 200；`api-success`（真实面板/agent） |
| DELETE | `/tunnels/{id}` | 204；`api-success`（真实面板/agent） |
| GET | `/visitors` | 200；`api-success`（真实面板/agent） |
| POST | `/visitors` | 201；`api-success`（真实面板/agent） |
| GET | `/visitors/{id}` | 200；`api-success`（真实面板/agent） |
| PATCH | `/visitors/{id}` | 200；`api-success`（真实面板/agent） |
| DELETE | `/visitors/{id}` | 204；`api-success`（真实面板/agent） |
| GET | `/ws` | 阶段三待完成，已知 501；阶段三必须验证及测试重连 |

`/instances/{id}/logs` 属于阶段二 O3；`/overview`、`/system/info` 和 `/ws` 为协调者明确暂缓项，不计阶段一失败。表中不含 stats、告警、备份、升级等后续阶段接口。
