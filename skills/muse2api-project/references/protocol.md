# 高级原生创作项目协议

实现为独立 advanced 网关；原兼容模式合同保持。已有授权入口和 API Key 的调用者可使用任意 HTTP 客户端接入；Python 脚本、Skill 和本地 manifest 均为可选工具实现。默认单用户实例，本协议不自动提供客户账号数据库。

## 1. 要解决的事情

一个外部 AI 或其他应用使用自己的 API Key，为一项需求创建项目绑定，并持久保存需求与服务器签发的 `mcv-…` 会话 ID 的关联。后续图片生成、指定图片修改和视频生成，绑定到该项目的同一 Muse 原生会话。另一项独立需求创建另一条项目绑定。同一个 Key 可以有多个项目；关联可以存入应用数据库、KV 或文件，不要求在本机创建 manifest。

服务器持久保存 `owner → mcv → 已认证上游工作区及 SID → 每轮 ACK/资源` 的关联。调用者只收到不透明的 mcv/turn/file/video ID，不传入 Muse SID，不接触上游登录会话。API Key 是鉴权身份，不是对话 ID；会话历史与缓存也不是同一个概念。

工作区绑定使用认证后 `/api/session` 本次成功返回的 `assigned + vm_id` 的带域摘要，不使用每次登录随机生成的 SDK 连接 ID、Cookie 摘要或自填邮箱。SDK 的 IdentityVerified 实际表示核对到邮箱，不等同于工作区是否已认证。2026-11-28 的只读核对确认该接口没有返回账号/邮箱，因此这里不宣称取得或验证了官方 AccountID。

恢复登录或重启后，fresh 工作区标识相同就可继续原项目；工作区改变则返回 upstream_workspace_changed，不偷偷新开 SID。每次追加还会用原 SID 查询并验证前轮 user ACK，锚点缺失时不发新提示词。首次空项目尚无上游内容，首条创作使用已认证工作区建立该 SID；缺 fresh assigned/工作区证据时返回 upstream_identity_unverified。即使同一官方账号发生工作区迁移也会保守拒绝，需要另行核对迁移，不猜测二者相同。

登录时的工作区检查与执行时的检查都保留：SDK 在真正取得连接 lease 后，再核对该连接的实际 VMID 与本轮 ExpectedWorkspaceID；不一致时，在 history/聊天提交之前停止。这也覆盖“登录校验后、首次生成前工作区被重新分配”的情况。新创作确认0提示词提交后可记录failed；恢复原unknown遇到该错误仍保留原unknown，不将原创作误判为未执行。

当前 v1 只为 `images/generations`、`images/edits`、`videos` 绑定原生会话，能力声明为 `bound_chat: false`。旧 `chat/completions` 的文字、图片和附件理解合同保留，不能给它加本协议的会话头并假定已成为原生多轮聊天。

## 2. Base URL、鉴权与身份

HTTP 客户端使用调用者配置的授权入口；本文的 `base_url` 定义为末尾不带 `/v1` 的服务根，例如 `https://muse-api.example.com`，以下路径已包含 `/v1`。若传入地址已带末尾 `/v1`，直接 HTTP 实现应先统一去除这份末尾前缀、保留其他路径，再拼接本文路径，避免 `/v1/v1`。Authorization 为调用者的 Bearer Key，不把凭据放 URL 或 prompt。使用已有云端入口不需要本机监听端口或服务器 SSH。

附带 Python 调用器用 `MUSE_BASE_URL` 指定入口，允许带末尾 `/v1` 并自动规范化；调用云端时显式配置该变量，其本机部署默认值不是云端目标。本文描述接口合同，示例不自动执行；阅读文档或离线接入检查不需要发出真实 HTTP 请求。

默认高级网关是单用户：所有客户端共享一枚实例 Key 和持久 owner。每个项目分配独立 mcv/SID；同 Key 不同客户端共享权限，不构成多租户。公网请求不能指定 X-Muse-Owner，默认网关会拒绝该头。owner 标识存私密数据目录，不随 Key 字符串变化；调用方保存的关联应区分入口与凭据权限域。附带调用器的 scope 包含 origin 和 Key 摘要，更换 Key 后的旧关联/manifest 必须核对迁移，不能绕过 unknown。

自建多客户中转时，只在私有内部入口显式启用MUSE2API_TRUST_RELAY_OWNER=true。受信边缘认证客户，用稳定的user/key命名空间生成64位hex owner并覆盖内部Authorization；丢弃公网owner、Cookie与任意头。内部网关Key不能发给客户。Sub2API/NewAPI/CPA需自定义控制端点、头白名单、资源归属和幂等接线，不因填一个OpenAI上游地址自动获得这些能力。

## 3. 能力握手与控制端点

| 方法与路径 | 用途 | 模型调用 |
|---|---|---|
| `GET /v1/muse/capabilities` | 查询协议版本与能力 | 0 |
| `POST /v1/muse/conversations` | 创建项目绑定，或以原幂等身份取回绑定 | 0 |
| `GET /v1/muse/conversations` | 列出当前 owner 的项目 | 0 |
| `GET /v1/muse/conversations/{mcv}` | 查询项目当前 revision 与未完成轮次 | 0 |
| `GET /v1/muse/conversations/{mcv}/operation` | 用原 Idempotency-Key 查原轮次 | 0 |
| `GET /v1/muse/turns/{turn}` | 查询原轮次、资源及状态 | 0 |
| `POST /v1/muse/turns/{turn}/recover` | 显式恢复原 ACK 所对应的执行结果 | 不提交新创作 |

`mcv` 格式为 `mcv-` 加 48 位小写十六进制；turn 为 `mtu-` 加 48 位小写十六进制。文件为 `file-…`，视频任务为 `video-…`。示意中的省略号不能直接用于调用。路径和方法严格匹配，不使用 query 携带 Key、SID 或项目状态。

基础项目能力响应如下；async_images 是可选增量，实际为 true 才使用图片异步：

```json
{
  "object": "muse.capabilities",
  "protocol_version": "muse-creative-v1",
  "native_conversations": true,
  "media_operations": true,
  "operation_lookup": true,
  "bound_chat": false,
  "input_mode": "delta",
  "native_recovery": true,
  "async_images": true
}
```

404、405、版本不符或所需布尔能力缺失时，项目调用器停止，不回落为重传历史的聊天请求。`GET /v1/models` 返回三个模型，只能证明该接口和当前鉴权链可用，不能证明原生会话、上游执行或媒体生成已经验收。

创建项目需要单值 `Idempotency-Key`，请求为严格 JSON：

```json
{
  "client_id": "my-http-app",
  "client_chat_id": "your-project-unique-id",
  "title": "白瓷杯短片",
  "mode": "native",
  "input_mode": "delta"
}
```

client_id/client_chat_id 只能用字母、数字和 `_.:-`，长度 1–128；上例仅说明格式，调用器为真实项目生成并持久保存唯一标识。title 最多 512 字节。控制 JSON 上限 8 KiB。不支持的字段会被拒绝。相同创建幂等身份和输入返回原绑定；同 owner 下相同 client_id/client_chat_id 改用另一创建身份会冲突，不偷偷新开 SID。

创建成功响应 HTTP 201，`object: muse.conversation`，包含 `id`、client_id/client_chat_id/title、`mode`、`input_mode`、`revision`、`confirmed_revision`、`state`、`pending_turn_id`、created_at。首次 revision/confirmed_revision 均为 0，state 为 `pending_first_turn`。创建只持久分配 SID；首条创作才在上游实际使用这条会话。

## 4. 绑定媒体请求

在原有媒体请求之上增加三个单值头：

```http
Authorization: Bearer <调用者自己的Key>
Idempotency-Key: cup-image-001
X-Muse-Conversation-Id: <创建返回的真实mcv>
X-Muse-Expected-Revision: 0
```

`Idempotency-Key` 是一件新作品的稳定请求 ID；不是会话 ID。建议采用调用器限制的 1–128 位字母、数字、`_.-`，同一个 Key 的全部项目中保持唯一。服务器将端点、输入、mcv、expected revision 共同纳入幂等指纹。相同身份修改任一项会冲突。

绑定创作不发送 `X-Muse-Task`；非空值会被拒绝，防止客户端的标题、摘要等辅助任务意外追加进创作会话。辅助任务使用其自身的非创作调用合同，不能复用项目媒体轮次身份。

| 方法与端点 | model | 输入与主要参数 | 输出 |
|---|---|---|---|
| `POST /v1/images/generations` | `muse-image` | prompt，n=1..4，可选图片参考；项目 CLI 无参考时用此端点 | 默认同步 image/data；能力确认并 async:true 时 202 muse.turn，GET 原 turn 取得 data |
| `POST /v1/images/edits` | `muse-image` | prompt，至少一张明确图片参考，n=1..4 | 默认同步 image/data；能力确认并 async:true 时 202 muse.turn，GET 原 turn 取得 data |
| `POST /v1/videos` | `muse-video` | prompt，可选图片参考；不传 n/response_format | 异步 video 对象及固定 video-ID |

最小图片 JSON：

```json
{"model":"muse-image","prompt":"白色桌面上的白瓷杯，柔和自然光","n":1,"response_format":"url"}
```

最小编辑 JSON：

```json
{"model":"muse-image","prompt":"保留杯子与机位，把背景改成浅灰色","n":1,"response_format":"url","input_reference":[{"file_id":"上一步实际返回的file-ID"}]}
```

最小视频 JSON：

```json
{"model":"muse-video","prompt":"延续参考图，固定机位，杯边光影缓慢移动，约4秒","input_reference":[{"file_id":"选定图片实际返回的file-ID"}]}
```

以上 file-ID 为说明占位符，必须替换为同 Key 的真实图片文件 ID。修改图片要明确引用目标图片；“同一个 Muse 会话”不能代替指定父资产。视频修改在本版本中是基于提示词/图片参考的新一轮视频生成，不是对现有 MP4 进行原生剪辑或视频参考重绘。

媒体接受 JSON 或 multipart/form-data。JSON 参考字段为 `input_reference`、`image_url`、`image_urls`；参考值可为单个字符串、单层数组，或带一个来源的对象 `{"url":…}` / `{"file_id":…}` / `{"b64_json":…}`。支持同 Key 图片 file-ID、符合校验的图片 data URL/编码，以及公共 HTTPS 图片；远程 URL 有 SSRF、重定向、容器与大小校验。multipart 图片文件字段为 `input_reference`、`image`、`image[]`。推荐用附带 CLI 构造，不手写二进制表单。

图片参考最多 4 张，支持 PNG/JPEG/WebP/GIF；单张最多 10 MiB，总参考数据最多 24 MiB，整个媒体请求最多 36 MiB。生成后的大图下载与再次作为参考的大小限制不同：生成文件可下载，不代表超过 10 MiB 的文件可原样重新作为参考。n 是期望/返回数量上限，不保证上游严格产出该数量；视频最多选取一个可下载成品。

未知字段会被拒绝。本版本没有原生 `seconds`、`size`、`seed`、工具调用或独立 TTS 接口；时长、画面比例、音轨要求可写入 prompt，但不构成硬参数保证。相同 SID 可保留上下文，不保证人物外观、音色、配乐或采样一致，也不声明无限上下文。

新派发的图片生成和改图会在原提示词之后补充输出要求：明确静态 image、请求的数量、返回真实图片文件，有参考图时明确按参考编辑或变换；视频会明确 video 及真实视频文件。原提示词、参考文件、输入指纹和幂等身份保持原样。这是适配器发送给上游的文字约束，没有增加原生媒体 `mode`、`seconds` 等硬参数，也不保证上游一定按数量或类型完成；仍须核对实际媒体。该补充只用于新创作派发，不会重写旧 RID、旧 unknown 或 recover 的原轮次。

## 5. 轮次、版本与状态

每次新的创作先持久 `reserved`，再持久 `running`，最后才调用 SDK。reservation 将会话 revision 加一；只有确认的 `completed` 或 `failed` 才推进 confirmed_revision 并释放 pending。服务端按上游账号串行执行；同一会话不会并发追加轮次。不同项目也可能因该账号繁忙收到 429。

| turn 状态 | 含义 | 下一步 |
|---|---|---|
| reserved | 已留轮次，尚未进入可执行阶段 | 查询原 turn；不要新创作 |
| running | 原轮次正在执行或恢复 | 继续查询原 turn/video |
| unknown | 已执行与否或产物尚不能确认，保留围栏 | 原身份查回执；有原 ACK 时可显式 recover |
| completed | 已保存原 ACK 与可用输出 | 下载并验收；下一件新作品使用新 RID |
| failed | 已确认失败或重启确认未派发 | 保留记录；另一次创作需要明确新需求和新 RID |

会话资源 state 为 `pending_first_turn`、`ready` 或 `blocked`。下一轮发送前查询会话，要求 revision==confirmed_revision、无 pending，然后保存本轮 expected revision。出现 revision conflict 时先核对正在工作的其他调用器，不能直接加一重发。旧 turn 的 `muse.revision` 固定为该轮版本；其 confirmed_revision 不超过该轮 revision。会话当前全局版本以 GET conversation 为准。

媒体响应体中的 `muse` 及允许透传的响应头包含：conversation_id / `X-Muse-Conversation-Id`、turn_id / `X-Muse-Turn-Id`、revision / `X-Muse-Revision`、confirmed_revision / `X-Muse-Confirmed-Revision`、state / `X-Muse-Turn-State`。不会返回 native SID 或原生 ACK。异常时也应保存能够校验归属的 muse 元数据。

原生轮次执行失败或产物无法确认时，网关向标准错误输出写入固定字段的诊断事件，保留公开 turn/mcv、生成或恢复阶段、耗时、固定终态与原因类别；SDK 原始错误只转换为允许的类别和标记。日志不输出原生 SID、ACK、owner、提示词、资源地址或原始错误文本。日志不会改变 unknown 围栏或触发重放；出现匹配媒体缺失时仍保留原操作并按原身份查询。

未启用 async:true 的 image 未完成重取响应通常为 HTTP 409；已失败通常为 503，并带 muse。video 新创建返回 202；后续 GET 返回同一 video-ID 与 status：reserved 映射 queued，running 映射 in_progress，unknown/failed/completed 保持相应状态。HTTP 成功、queued 和 ACK 均不代表作品生成完成。

## 6. 查询、恢复与下载

收到完整 turn-ID 后，只 GET `/v1/muse/turns/{turn}`。丢失 HTTP 响应而只有原 RID 时，调用：

```http
GET /v1/muse/conversations/{原mcv}/operation
Authorization: Bearer <原Key>
Idempotency-Key: <原RID>
```

404 只表示当前 owner/项目下查不到该轮，不能据此自动 POST 新创作。保留 `needs_reconciliation`，由操作者结合原回执核对。不要换 RID、Key、机器或回执目录绕过未知状态。

明确要求恢复时，只 POST 原 turn 的 `/recover`，不提交 prompt 或新图片。服务器只允许未知且有已持久原 ACK 的轮次，并核对原工作区；已完成/失败返回原结果，运行中拒绝重入，缺 ACK 则 `native_ack_unavailable`。SDK 恢复按原 SID+原 user message ACK 查询和提取该轮产物，不调用 Generate 或 `/chat/stream`；底层连接仍可能鉴权、唤醒/注册节点或处理既有执行的批准，因此不能宣传成“所有上游请求都是 GET”。

标准资源端点为 `GET /v1/files/{file}`、`GET /v1/files/{file}/content`、`GET /v1/videos/{video}`、`GET /v1/videos/{video}/content`。项目调用器为资源 GET 携带原 mcv，使服务器使用持久 owner 检查；不能把 URL 交给无鉴权浏览器并假定是永久公开链接。完成的图片 turn 的 result 使用 url 格式，便于恢复下载；即使原请求选择 b64_json，也仍保存 file-ID。

## 7. 持久性与兼容边界

Gateway 的 `creative/state.json` 保存会话、原工作区/SID、版本、ACK、幂等索引、输出 file-ID 与引用 SHA。数据目录只能由一个 writer 实例打开；服务重启时原 running 转 unknown，原 reserved 因 SDK 尚未调用而转为 failed/not_dispatched。写盘失败会停止后续更新，重载持久状态后再决定恢复，不能凭未落盘的内存结果宣告成功。

调用方持久保存项目身份、入口/权限域、mcv、原 RID 与原请求指纹、版本、状态、引用/父资产 SHA、turn/video/file-ID 和下载结果。数据库、KV 或文件都可以承载这些关联；凭据走独立私密配置，关联记录不嵌入 Key、Cookie、裸 SID 或 base64 正文。更换应用或设备仍保留原身份、原请求和 unknown 状态，跨机器依靠服务器串行、revision 和持久幂等。

附带 Python 调用器使用本地 manifest 实现上述关联；canonical receipt 位于当前用户 `~/.muse-cloud-api/<scope>/`，manifest 只是它的投影与引用，旧 unknown 不被覆盖为新回执。这些路径和文件格式不是 HTTP 协议要求。工具的文件锁只保护该机器同一 manifest，不能代替服务端版本与归属保护。

原 legacy 请求不加绑定头时沿用既有行为。旧视频有持久任务幂等；旧图片/聊天不能因此被说成已有新的持久执行幂等。旧聊天的角色历史是由适配器显式序列化进 prompt，并非本协议的原生 SID 绑定。旧附件理解可使用 PDF、WAV/MP3、MP4 的现有 Chat 文件合同；本候选未把音频/PDF/MP4 加为媒体生成参考，也没有把理解接口变成工具执行接口。

这是一层非官方适配协议。账户是否有权使用对应 Muse 能力、限额、地区和会话有效期仍由上游决定；接口包装不扩张 Meta 官方账号权益。公开部署、分享或商业用途须另行核对相应许可与条款。

## 8. 会话、缓存和素材不是同一层状态

本协议的 mcv/SID 保存创作上下文，ACK 用来定位轮次；调用方操作回执（附带工具称 canonical receipt）和服务端幂等索引用来识别同一操作，文件存储保留真实素材，受信边缘的资源索引记录资源归属/计费。它们各有用途，不能互相替代。重复 RID 返回原结果是操作去重，不代表模型提示词缓存命中。

本次没有实现或宣称上游 prompt/KV cache、缓存折扣、固定缓存时长。会话历史存在不保证全部历史始终在模型当前上下文中；SDK 只预检前轮 ACK 是否还在当前 history 窗口，无法确认时停止，不偷偷新开 SID。缓存命中、同一上游账号的路由粘性，以及该账号中同一条原生会话，是三个独立条件。同一个 Key 也不会自动决定其中任一项。

实现定位：`advanced/gateway/creative.go`和`creative_store.go`；SDK由`advanced/sdk.patch`构建到被Git忽略的`runtime/advanced-sdk`；项目调用器位于`skills/muse2api-project/scripts`。公开模式自己的验证记录见`docs/verification.md`，不把其他部署的成功扩大为你的账号通过。

## 9. 图片异步接收与原任务查询

2026-12-01 客户端与协议增量：仅当实际 `GET /v1/muse/capabilities` 返回布尔值 `async_images:true` 时启用。本文说明源码合同和调用方法，不把本机离线验证当作目标服务器已经部署或账号生成成功；生产部署和真实验收需另行确认。

只对 **native 项目中的全新图片/改图操作**，在 `POST /v1/images/generations` 或 `/v1/images/edits` 请求体增加 `"async":true`；同一 mcv 可以继续新增操作，不需要为每张图新建会话。JSON 使用布尔值，multipart 使用同名文本字段 `true`，图片引用形式和限制保持原合同；继续使用该操作保存的 `Idempotency-Key`、`X-Muse-Conversation-Id`、`X-Muse-Expected-Revision`，没有新增异步头或独立图片任务路由。旧 RID 不补字段，视频不接受这个图片 async 字段。

新任务先持久化原 turn 并启动该轮后台执行，立即返回 HTTP 202 的任务句柄。下面的省略 ID 是格式示意，实际必须使用响应中的完整 ID：

```json
{
  "id":"mtu-<48hex>","object":"muse.turn","kind":"image","state":"running","async":true,
  "muse":{"conversation_id":"mcv-<48hex>","turn_id":"mtu-<同顶层ID>",
    "revision":1,"confirmed_revision":0,"state":"running","async":true}
}
```

image 和 edit 的 kind 都为 image，原端点由调用方持久保存的操作记录绑定。初始 202 可能没有 result/data；它只证明接收了原轮次，不证明图片成功。确认版本不得超过该轮版本；极快完成时 running 快照的 confirmed_revision 也可能已达到 revision，不应硬编码减一关系。

随后仅 `GET /v1/muse/turns/{原turn}`。HTTP 断开且没有 turn-ID 时，使用原 mcv 和原 RID 的 operation GET 查回同一轮次；不再发送原提示词。完成后响应为同一个 muse.turn，顶层和 muse 继续 `async:true`，`state:completed` 且包含 `result:{created,data:[{file_id,url}],muse:{...}}`。GET 的图片结果始终是 file-ID/鉴权 URL 格式，原 POST 即使选择 b64_json 也不改变 GET 合同。保存真实 data 后按原 Key/mcv 下载并校验 SHA。

任意 HTTP 客户端都可按上述流程只查询原 turn；等待间隔与总等待时间由应用管理，超时或中断后也继续原 turn/operation 查询。附带 Python 项目调用器自动执行该流程，默认最多等待 900 秒，随后可用 `resume --request-id <原RID> --wait --timeout 900` 接续。若 turn 声称 completed 却没有真实 result.data，保存 needs_reconciliation 并停止，不能把接收 ACK 当图片，也不能再提交一份来补图。显式 recover 仍受原 ACK 和工作区约束，本次没有增加自动 recover。

调用方为每个新图片操作保存原同步/异步模式和原请求体指纹；附带工具将该本地记录字段命名为 delivery_mode，它不是新的 HTTP 参数。能力升级只影响新操作：旧 RID 固定原模式；工具的旧 manifest 没有该字段时按 sync 校验；原 unknown、操作回执和原 hash 保留，不向旧请求补 async、不改 hash、不换 ID 或账本绕过未知状态。后台异步只改变 HTTP 等待方式，不增加模型并发，也不保证上游会完成。

没有 async_images:true 时，新调用器兼容旧同步图片合同；省略/false 保持旧同步行为。legacy 未绑定图片不会自动成为持久 turn。同步图片可能在外层代理超时后仍占用网关执行槽；不应靠延长客户端超时或重复 POST 解决。`gateway_busy` 是网关共享执行槽繁忙：同一网关实例的 chat、图片、视频、多个 Key、项目和客户端共享并发 1；不同实例/账号的容量另行核实。429 不自动等同于 Meta 限流，524/5xx 也不能证明请求没有执行。先查询原 turn/operation 和在途状态，不自动 POST 重试。


## 10. 账号池与可信结算关联

可选的 [Router](https://github.com/anagnoraxis/muse2api/tree/main/advanced/router#readme) 位于可信 Relay/Bridge 与独立 Gateway 之间。每个槽位对应独立授权账号、独立数据目录和执行锁。仅新项目分配槽位；原 mcv、turn、file、video、operation 查询和恢复始终回原槽。客户端继续保存项目关联，不指定上游账号；一个 Key 的不同项目可以分配到不同槽，单项目仍串行。已经 ACK、未知或失去响应的操作不得换号重新生成。

推荐创建项目后携带原 X-Muse-Conversation-Id 上传，再在该项目引用 file-ID。跨槽已有 file-ID 不自动复制；需要迁移时明确选择原本地文件，在目标项目重新上传。同 Key 的项目连续性不等于跨 Key 资源授权；换 Key 不自动继承，也不能用新 Key 重发旧 unknown。

完成 video 的 seconds、width、height 来自保存的实际媒体元数据，native video 与 turn.result 采用相同来源。MP4 以实际视频轨道容器元数据优先；缺时长、损坏或不能可靠计量时省略 seconds，不能默认一秒或采用提示词时长。seconds 是输出元数据，不是新增的生成硬控制；容器时长可读也不代表完整解码、音轨或内容质量已验收。

可信计费 Relay 可在清除客户伪造值后发送单值 X-Muse-Billing-Task（64位小写hex）。只有显式 trusted relay-owner 模式接受；standalone 拒绝。该关联随初始执行意图和生成文件持久保存，在 turn/video/file JSON 中返回 billing_task_id，内容响应携带同名 X-Muse-Billing-Task。旧无关联任务不被追认新计费身份；相同原操作不能改关联。此 ID 只是服务间关联，不能替代鉴权、owner 或结算证明。

内部 GET /v1/muse/billing-tasks/{64hex} 按已认证 owner 查询该原任务，覆盖 native 轮次与有新关联的 legacy 图片/视频；它不调用 Generate 或 recover。外层 Relay 不应将该入口直接作为客户 API 暴露。Router 按原持久意图固定槽，不依赖客户先收到作品 ID；所有代理需保留关联和 owner 的可信来源。

Gateway 和 Router 不替代中转站的钱包与结算账本。收费中转应在派发前持久登记原请求和报价/资金预留，完成后以真实媒体计量在同一持久事务完成收费、日志与状态；状态查询、直接下载和无人轮询后的后台处理共用原任务。待计量、待支付、失败与已结算须分开，不用零费用错误日志代替结算成功。余额或额度耗尽可以阻止新创作，已结算资源仍须在有效 Key 与正确 owner 下可取回。具体费率、币种和预留规则由各部署明确声明，本协议不预设维护者站点或价格。


### 可选收费中转的能力与状态

中转可在 capabilities 返回 relay_billing。仅在实际声明 version=2 与 reserve_header=X-Muse-Billing-Reserve 时采用该扩展：图片按服务公布的完成任务单位，视频按实际媒体秒数向上取整，价格在准入时冻结。金额单位由 reserve_amount_unit 标明；account_balance_unit 不等于宣称美元或人民币。普通 Gateway/Router 不负责钱包，不伪造此能力。

视频的可选 X-Muse-Billing-Reserve 是资金预留，不是 max_spend。默认值可能缩小到可用余额与原 Key 限额，客户显式值不足则拒绝；实际费用可超过预留，不足时保留原任务与 payment_pending。它不控制上游生成时长，也不允许生成器接收新的 seconds 参数。应先确认调用者的费用授权，不通过提高预留自动重做作品。

服务端以独立 billing:{state,request_id} 报告财务情况，不能把它塞入 muse.state。muse_settlement_pending 需要区分 measurement_pending（实际媒体计量未确认）与 payment_pending（资金不足）；前者交服务方核对，后者补足费用后查询同原任务。muse_settlement_unavailable/网络错误均不授权重发；202、queued、running 保持原任务查询流程。已结算本人资源允许零余额/限额耗尽下读取，撤销/过期 Key 仍拒绝。

明确未派发须有可信中转原请求的持久证明，不能仅凭 400/429/503 或查询404。客户端只在严格的 X-Muse-Dispatch-State:not_dispatched 与 X-Muse-Billing-Task 原关联、响应来源、请求/项目一致且无 turn/ACK/unknown 等矛盾证据时，记录原操作的未派发终态。原 RID 不再次 POST，原投递证据不删除。修正输入后的明确新操作采用新的稳定身份；旧 unknown 不因版本升级自动改成未派发。muse_financial_close_pending 即使证明没有创作，也只表示资金释放仍待核对，不能宣称退款成功。

若创建响应丢失，支持此扩展的收费中转可通过原 `GET /v1/muse/conversations/{mcv}/operation`、原客户 RID 与原 binding 返回持久未派发证明。只有 HTTP 200、两项单值证明头，以及正文 `object:muse.operation`、`state:not_dispatched`、`dispatch_state:not_dispatched`、相同 `billing_task_id`、原 `conversation_id` 和原客户 `request_id` 全部一致，且没有在途/输出矛盾时，客户端才接受。这个 GET 不创建 turn 或作品。普通 404、一般失败正文或缺少证明头不能解除未知状态。

配套调用器把这类查询确认单独保存为绑定原 canonical 回执 SHA、请求指纹及权限域的 resolution；原未知投递回执保持原字节。后续 resume 可在本机读取已验证的终态，不再发原 POST。该扩展只表示创作未派发；资金是否完成释放仍以独立 billing 状态为准。
