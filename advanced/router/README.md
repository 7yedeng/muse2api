# Muse 账号槽位路由

独立的 Go 标准库 HTTP 服务。可信 Relay 保留一个 Muse 专用入口，在其后由 Router 把新项目分配到多份独立 Gateway。每份 Gateway 必须对应独立授权账号、独立会话目录及原有执行锁；Router 不读取、复制或迁移上游登录会话，也不增加单个 Gateway 的创作并发。

```text
客户 Key → 鉴权/计费 Relay → 私有 Bridge → Router :18690
                                            ├─ slot primary → Gateway :18688
                                            └─ slot second  → 独立 Gateway
```

当前实现通过两个独立 fake Gateway 验证多槽流程。部署现场如果只有一份授权会话，实际上线仍只有一个有效槽；配置多个端口不能证明多个独立账号或额外容量。

## 启动与可信边界

需要 Go 1.24 或更高版本；无第三方依赖。在本目录执行：

```sh
go test ./...
go vet ./...
go build -o muse-router .
./muse-router -config /private/path/router.json
```

以 `router.example.json` 为模板。示例的第二槽默认禁用；若尚未准备第二个账号，可先删除示例第二槽，首次启动后不要再删除已有槽。配置中的 `key_env` 是环境变量名称，环境变量值至少 24 字符，配置文件不保存 Key。入口和各槽可使用不同 Key；迁移原 Bridge 时可直接引用现有受保护环境中的 Key，不复制会话。

必须显式设置 `trust_relay_owner: true`。Router 始终要求单一有效 Bearer 认证和单一、严格 64 位小写十六进制 `X-Muse-Owner`。它只能放在会验证最终客户并重新派生 owner 的可信 Relay 后面；Router 的入口 Key 是服务间凭据，不能发给客户。持有此凭据的服务属于 owner 信任边界。

监听只允许数字 loopback IP（默认 `127.0.0.1:18690`），不提供 setup、admin 或公开健康管理页。注册表只读取本机受保护文件，不接受客户指定上游 URL、Host、路由头、Cookie 或转发凭据。槽 URL 只允许数字 loopback HTTP 或标准证书验证的 HTTPS，不接受 URL 用户密码、路径、查询、fragment；禁止重定向、环境代理和跳过 TLS 验证。同一 URL 不能注册为两个槽。远程 Gateway 需要由操作者提供可信 HTTPS 入口，Gateway 自身的本地访问限制仍须保留。

配置文件、状态文件及其祖先路径拒绝符号链接。Unix 上配置/状态/锁文件要求 0600，状态所在目录要求 0700；写入采用同目录临时文件、file fsync、原子 rename 和 directory fsync。Windows 使用 OS 独占文件锁和 FlushFileBuffers 后 rename；Go 的 Unix 权限位不代替 Windows ACL，操作者必须为配置、状态目录和环境配置设置仅服务账号可读写的 ACL。Windows 标准库不能执行目录 fsync，因此断电持久性以部署文件系统保证为限；推荐生产在支持目录 fsync 的 Linux 本地文件系统运行。

OS 文件锁保证一个状态文件仅一个进程持有，崩溃后由 OS 释放；不删除锁文件来绕过运行进程。不要将此文件锁用于 NFS、共享文件系统或多机部署。安全关闭服务后连同状态文件备份。不要清空状态来“解锁”未知任务。

已有槽 ID 和 URL 固定保存在状态中，移除或改指向会拒绝启动。首次启用的 `legacy_default_slot` 也持久固定：即使尚未读取任何旧资源，之后也不能改到另一个账号；可清空配置暂时关闭旧资源 fallback，但不会清除已保存的默认槽身份。暂时停用槽应设置 `disabled: true`，历史资源仍回原槽；Gateway 的 URL 身份不得改指向另一个账号。Key 可以在同一账号上轮换，不能用换 Key 冒充资源迁移。添加真正独立的新槽不会改变旧映射。

## 路由与执行围栏

- 只新项目及没有绑定资源的全新 legacy 创作分配槽位。分配前只读检查各候选的 `/health` 为 `status=ok, upstream=ready`，再按项目数选择较少槽，平手轮转。忙碌、鉴权、限额和故障会对新分配冷却 30 秒；已绑定项目、资源、上传默认槽和原执行意图始终回原槽。Router 不自动从失败槽换号重发。
- 创建前持久保存 `hash(owner + Idempotency-Key) → slot + 请求指纹`，同一 owner 所有端点共用一个命名空间。HTTP 创作仅一次网络尝试，使用全新 HTTP/1 连接、禁用 keepalive 和 Transport 可重放 body，避免库层透明重试。
- 同 RID 并发只有一个请求能 dispatch；其余得到 `409 operation_in_progress` 或已经持久保存的原始回执。已收到 ACK 的 unknown 回执可重复读取原回执，不会再次创作。没有完整回执的断连、超时、异常响应和 SSE 创作保留围栏，再次 POST 得到 `409 operation_dispatch_unknown`，只能查询原任务。
- 指纹包含端点、项目、预期版本及语义 JSON；multipart 保存文件名、MIME 和内容 SHA256，忽略随机 boundary 与无关标量字段排列，同时保留 `image`、`image[]`、`input_reference`、`image_url`、`image_urls` 所有参考别名之间的全局 wire 顺序。交换不同别名参考图同样属于参数变化。改 prompt、参数、引用、文件或端点会返回 `409 idempotency_conflict`。
- 新项目身份 `owner + client_id + client_chat_id` 也在发送前占位；换 RID 不会把同一项目身份误建到另一槽。项目创建已经落在 Gateway 但响应断开时，同 RID 再请求只对原槽做 GET conversations，按完整创建字段唯一核对并恢复原项目，不再 POST。
- 项目、turn、file、video ID 原样透传。返回的资源 ID、项目/turn/revision context 先保存再交付；响应持久化失败返回 503，且该进程整体停止后续分派和交付。资源 ID 与另一 owner/槽冲突也整体 fail closed。
- JSON 嵌套的 `file_id`、input_reference、image_url、聊天 `file_url`/`file_data`、字符串/对象 `video_url`、音频 file_id/url/data 及其 API 文件 URL 均检查 owner 和槽。一份请求的项目与所有已有资源必须属于同一 owner 和同一槽；跨 Key 返回 404，跨槽返回 409，不自动重传参考素材。客户的 revision/pending/RID 等 409 业务冲突不会冷却整个槽；共享 busy/quota 429、认证或服务故障才影响其他新分配。

原生项目/绑定操作继续要求客户端 RID。为兼容既有 legacy/上传协议，不带 RID 的 legacy 创作和文件上传允许单次派发，并保存内部唯一执行意图；客户端没有可查询的 RID，因此应始终为这些请求也提供稳定唯一的 `Idempotency-Key`。Router 不从 prompt 猜测两次无 RID 调用是否同一操作。

## 上传与旧资源

推荐先创建项目，再上传：

```http
POST /v1/files
Authorization: Bearer <服务间 Router Key>
X-Muse-Owner: <可信 Relay 派生的 64hex owner>
X-Muse-Conversation-Id: <已有 mcv-ID>
Idempotency-Key: <唯一上传 RID>
Content-Type: multipart/form-data; boundary=...
```

项目头会把 multipart 文件原样送到项目槽。没有项目头的新上传为 owner 建立持久的默认素材槽，后续无项目上传也固定此槽；它不会让所有新项目都落在该槽。若后建项目落另一槽，引用该素材会明确返回 `409 cross_slot_reference`。应在目标项目下重新明确上传原本地素材，Router 不悄悄下载或跨槽迁移文件。

映射不存在时默认返回 `404 route_not_found`。仅在明确配置 `legacy_default_slot` 后，未登记的旧项目/turn/file/video 可转到指定旧 Gateway，再由其验证 owner；验证成功返回的 ID 才保存映射。首次直接 GET `/content` 也会在交付二进制前保存路径中的资源 ID，因此重启后不需要再次猜测归属。这个兼容路径不尝试任何其他槽，不会为了查询创建新任务。旧资源不能因更换客户 Key 自动继承。迁移前应保护旧 Gateway 原 data、session、creative 记录；明确旧默认槽不是重建丢失状态的万能恢复手段。

## HTTP 范围与聚合

保留现有 HTTP wire：

| 请求 | 路由 |
|---|---|
| POST/GET `/v1/muse/conversations` | 新建选槽；列表聚合 |
| GET conversation、`/{id}/operation` | 原项目槽，查询不创作 |
| GET turn、POST `/{id}/recover` | 原 turn 槽，恢复不变成新生成 |
| POST `/v1/images/generations`、`/edits`、`/v1/videos` | 项目或所有引用的原槽；全新 legacy 才选槽 |
| POST `/v1/files`，GET file/video 及 `/content` | 项目/默认素材槽或资源槽 |
| POST `/v1/chat/completions` | 引用素材槽或新 legacy 槽，支持 SSE |
| GET `/v1/muse/capabilities`、`/v1/models` | 所有启用槽的共同能力/共同 model IDs |
| 内部 GET `/v1/muse/billing-tasks/{64hex}` | 当前 owner 与该 task 对应的已持久意图槽 |

计费任务是私有 Relay 恢复入口，不应由外层 Relay 直接暴露为客户 API。新创作的 `X-Muse-Billing-Task` 可透传，但必须为 64hex 且与转发 RID 相同；查询只接受当前 owner 下已存在的意图，不凭另一个客户的 task-ID 推测槽。即使创建回包断连，查询也只读原槽，返回资源先保存；Router 不负责扣账，Gateway 和 Relay 仍分别负责任务身份、归属与结算。

返回的 `X-Muse-Billing-Task` 同样要求严格单值 64hex，JSON、缓存、SSE、二进制和资源 context 都保留；非法或重复响应头按未知回执处理，不能交付产物。Router 对一个已认证、尚无旧意图的新 billing 身份，若本地输入/引用/路由/槽不可用而真正未尝试创作 HTTP，会先持久保存拒绝回执，再返回 `X-Muse-Dispatch-State: not_dispatched` 与原 billing ID。内部 task GET 可按 owner 回读 `state=failed, dispatch_state=not_dispatched, billing_task_id`，该 ID 后续不能重新创作。若拒绝回执落盘失败，则不提供此证明。

已有意图、同 RID 并发中的另一请求、ACK/unknown、HTTP 尝试后的传输故障都不会由 Router 自行生成未派发证明。Gateway 自身的 4xx 原证明只在单值、同 billing ID、合法创建拒绝时保留并缓存，其内部 GET 200 拒绝回执还要核对 failed 状态和正文中的原 ID。外层结算应仅依据这个明确证明处理 fresh hold，不能按一般 4xx/5xx 或正文猜测是否已经提交创作。

转发 Gateway 的证明前，Router 先以 64 KiB 上限读取原始完整 JSON，拒绝重复字段并检查 state/turn/ACK/muse、原 task/CID/binding 和响应头上下文；只有没有矛盾证据时才替换原始错误文案。非法、不可读、超限、unknown/pending 或错 ID 的原回执只返回无证明的未知结果，不能通过净化错误正文将它洗成未派发事实。跨 Router 实际 HTTP 到 Python 客户端的回归同时验证这一边界。

业务响应头最多等待 13 分钟，覆盖同步图片和非 SSE chat 的合法 12 分钟处理窗口，并仍受单请求 20 分钟总截止限制；新分配前的健康检查单独使用 3 秒截止。

能力取共同支持值，布尔分歧按 false，非布尔分歧省略；models 取 ID 交集。任一启用槽不可访问时返回明确的 `503 pool_view_incomplete`，不把部分成功伪装成完整池视图。conversations 列表只显示 Router 已登记当前 owner 项目，或明确 legacy 默认槽二次 owner 校验的旧项目；不会把其他 owner 的返回行纳入列表。

当前列表使用 Gateway 的完整无分页列表，结果注明 `router_pagination=unpaginated_complete_active_slots`，不接受查询参数；禁用槽不在聚合列表内，其已知项目仍可直接查询。未来若 Gateway 增加分页，应先实现逐页覆盖再扩大此声明。失去创建回执的项目通过同 RID 的只读恢复纳入 Router 映射。

请求/JSON 响应最大 96 MiB，二进制内容最大 256 MiB，单条 SSE 行最大 2 MiB、总 SSE 最大 96 MiB，单请求最长 20 分钟。JSON 回执及索引总状态最大 256 MiB，超限 fail closed；这是小规模池的简单全文件存储，长期大量 base64 回执需要后续独立回执存储/归档设计，不能删除未决意图来腾空间。二进制和 SSE 流关闭上游 body；SSE 支持多行 data，每个 JSON 事件的资源先保存再输出，断流后不会自动重放创作。响应头已经发出的流若持久化失败，只能中断流，不能再把 HTTP 状态改成 503；客户端必须检查完整结束标记及实际文件完整性。媒体完整解码和真实生成质量仍属于 Relay/客户端独立验收。

## 测试证据与边界

`router_test.go` 启动两个独立、仅 loopback 的 fake Gateway，覆盖同 owner 双项目、跨 owner、连续 image/edit/video、引用与 multipart、同 RID 并发、语义指纹、unknown/断连、重启、原项目 GET 恢复、内部计费 task 只读恢复、写前及交付前持久化失败、历史槽移除/变更、单实例锁、legacy owner 二次校验、redirect 拒绝、能力交集、SSE、请求大小与状态损坏。

没有向真实 Muse 发请求、克隆上游会话或部署生产服务。fake 测试证明路由和执行围栏，不证明独立账号的真实额度、真实媒体完成质量或 Relay 实际扣账。
