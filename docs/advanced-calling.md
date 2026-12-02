# 高级创作项目调用 SOP

使用调用者配置的 Base URL 和自己已有的 API Key，任意能发送 HTTP 请求的客户端或外部 AI 都可以接入满足本协议能力的兼容实现。云端调用无需安装本地网关、开启本机端口或取得服务器 SSH；Python 脚本和 Skill 是帮助保存项目状态、查询及下载的可选工具。只有自行部署服务的人需要先阅读 `advanced-setup.md`。

本页提供请求模板，示例不自动执行。先离线确认调用者已配置目标入口、凭据和项目状态存储；只有收到明确的联网验证、查询或创作任务后，才在授权范围内向该入口发送请求，不猜测或探测某个站点。

先查询实际入口的协议能力；旧兼容模式不具备原生项目控制端点，能力握手不符时停止。全新 image/edit 只有在能力明确 `async_images:true` 时才提交 `async:true`，先接收 202 `muse.turn`，再只 GET 原 turn，取得真实 `result.data` 后下载。无此能力保留原同步模式；源码和工具的离线验证不代表目标服务器已部署或账号生成成功。

旧 RID、旧 unknown 和 canonical receipt 保留原模式与原 hash，不补 async、不换 ID 或账本再 POST。`gateway_busy` 表示所绑定上游账号的执行槽繁忙；单账号默认并发 1，chat/媒体及多个 Key/项目/客户端共享该账号执行槽；外层超时后原执行可能仍在进行。429、524 或等待中断后先恢复原操作，不自动重试创作 POST。完整响应和边界见协议中的“图片异步接收与原任务查询”。

## 0. 任意 HTTP 客户端的最小流程

本节的 `base_url` 指末尾不带 `/v1` 的服务根地址，例如 `https://muse-api.example.com`；以下请求路径已包含 `/v1`。若调用方给出的地址已带末尾 `/v1`，直接 HTTP 实现应先统一去除这份末尾前缀，再拼接本文路径，保留地址中的其他路径，不产生 `/v1/v1`。所有请求携带 `Authorization: Bearer <API_KEY>`。尖括号内容都是待替换的占位符，mcv、turn、file、video 必须使用实际响应中的完整 ID。

应用可用数据库、KV 或文件持久保存需求与 mcv、原 RID、原请求内容/指纹、版本、状态和产物的关联。下一条图片或视频需求是否沿用会话，由这份关联决定；不依赖某个客户端、Python 或 manifest 格式。

| 顺序 | 请求 | 保存或检查 |
|---|---|---|
| 1 | `GET /v1/muse/capabilities` | 核对 `muse-creative-v1`、所需项目能力及 `async_images`；0 模型调用 |
| 2 | `POST /v1/muse/conversations` | 创建绑定；保存响应 `id` 为 mcv、版本和状态；0 模型调用 |
| 3 | `GET /v1/muse/conversations/{mcv}` | 新创作前确认无未解决轮次、`revision == confirmed_revision`；保存本轮 expected revision |
| 4 | `POST /v1/images/generations` 或 `/v1/images/edits` | 用原 mcv、本轮固定 RID 和 expected revision 提交一次；仅在已确认能力时带 `async:true` |
| 5 | `GET /v1/muse/turns/{turn}` | 202 仅是原任务接收回执；只查原 turn，直到 completed 且有真实 `result.data` |
| 6 | `GET /v1/files/{file}/content` | 用原 Key/mcv 下载返回的真实 file-ID，保存并校验产物 |

先执行能力 GET，再以固定创建身份创建绑定：

```http
POST /v1/muse/conversations HTTP/1.1
Authorization: Bearer <API_KEY>
Idempotency-Key: <CREATE_RID>
Content-Type: application/json

{"client_id":"my-http-app","client_chat_id":"<UNIQUE_PROJECT_ID>","title":"白瓷杯创作","mode":"native","input_mode":"delta"}
```

`UNIQUE_PROJECT_ID` 为应用给这项需求生成并保存的唯一标识，使用字母、数字或 `_.:-`；不是 Muse SID。成功创建通常为 HTTP 201，首次版本为 0/0。创建请求没有创作提示词，不执行模型。另一项独立需求使用新的项目身份；接续同一需求使用已保存的 mcv。

确认能力和会话状态后，图片生成、改图、视频共用下面三条绑定头：

```http
Idempotency-Key: <THIS_OPERATION_RID>
X-Muse-Conversation-Id: <SAVED_MCV>
X-Muse-Expected-Revision: <SAVED_EXPECTED_REVISION>
```

每件新创作使用一个新 RID，并在同一 Key 的所有项目中保持唯一；该操作一旦提交，就保留它的 mcv、RID、expected revision、请求体及同步/异步模式。不同作品不能复用 RID，也不能为绕过 unknown 修改这些值。

下面是三种媒体请求的最小 JSON；每次只选择对应端点发送一次，均使用上述绑定头、Bearer 鉴权和 `Content-Type: application/json`：

| 需求 | 端点 | JSON 请求体 |
|---|---|---|
| 新图片 | `POST /v1/images/generations` | `{"model":"muse-image","prompt":"白色桌面上的白瓷杯，柔和自然光，无文字","n":1,"response_format":"url","async":true}` |
| 修改选定图片 | `POST /v1/images/edits` | `{"model":"muse-image","prompt":"保留杯子与构图，把背景改成浅灰色","n":1,"response_format":"url","input_reference":[{"file_id":"<ACTUAL_IMAGE_FILE_ID>"}],"async":true}` |
| 基于选定图片生成视频 | `POST /v1/videos` | `{"model":"muse-video","prompt":"延续参考图，固定机位，光影缓慢变化，约4秒","input_reference":[{"file_id":"<ACTUAL_IMAGE_FILE_ID>"}]}` |

前两行的 `async:true` 以能力握手为前提，不向旧 RID 补加；视频不发送这个字段。图片/改图返回 202 后保存原 turn-ID，仅 GET 原 turn。HTTP 200 也需检查实际 state；只有 completed 且有真实图片数据才能下载，completed 却缺 data 应停止核对。完成一轮后，先 GET conversation 取得当前全局版本，再为下一轮生成新 RID；不要根据旧 turn 自行加版本。

```http
GET /v1/muse/turns/<ORIGINAL_TURN_ID> HTTP/1.1
Authorization: Bearer <API_KEY>
X-Muse-Conversation-Id: <SAVED_MCV>
```

完成的图片位于 `result.data`，用其中真实 `file_id` 下载：

```http
GET /v1/files/<ACTUAL_FILE_ID>/content HTTP/1.1
Authorization: Bearer <API_KEY>
X-Muse-Conversation-Id: <SAVED_MCV>
```

视频本来就返回 202。保存实际 video-ID 和 `muse.turn_id`，随后 GET 原 turn 或 `GET /v1/videos/{video}`；只有 completed 且有可用视频时才 `GET /v1/videos/{video}/content` 下载，资源请求仍带原 Key/mcv。queued、running、ACK 或 HTTP 成功都不能当作成品。

响应中断且没有 turn-ID 时，用原 mcv 和原 `Idempotency-Key` 请求 `GET /v1/muse/conversations/{mcv}/operation` 查回同一轮次；429、524、unknown 或查询 404 均不自动重发创作 POST。显式恢复和错误语义见[协议](advanced-protocol.md#6-查询恢复与下载)。

若能力声明 `relay_billing.version=2`，HTTP 402 应读取独立的 `billing.state`：`measurement_pending` 等待服务方核对实际媒体计量；`payment_pending` 在调用者费用授权范围内补足后，只查询同一原任务。保存原 mcv、RID、turn/video 和 `billing.request_id`，不把待结算当生成失败而再 POST。`X-Muse-Billing-Reserve` 是资金预留，不是最高消费或生成时长限制，实际费用可能超过预留。已结算作品仍使用有效原 Key 读取，撤销或过期 Key 依然拒绝。金额单位、预留和状态以目标入口的实际声明为准，完整规则见[收费中转状态](advanced-protocol.md#可选收费中转的能力与状态)。

## 1. 可选：使用 Python / Skill 调用器

以下脚本示例是上面 HTTP 流程的一种可选实现。选择该工具时才需要 Python 3.10+ 和配套 `skills/muse2api-project/scripts/muse_cloud.py`、`muse_project.py`，均只用 Python 标准库。显式设置 `MUSE_BASE_URL` 为实际授权的云端 HTTPS 入口；CLI 允许地址带末尾 `/v1` 并会自动规范化，不需要再重复添加前缀。脚本的本机部署默认值不是云端目标。脚本拒绝远程明文 HTTP、URL 凭据和跨域重定向。使用自己实例的 Key，或受信中转给该调用者签发的独立 Muse Key；登录网站的密码、Meta 邮箱验证码和 API Key 是不同凭据。

先检查当前进程有没有 Key，只输出是否存在：

```powershell
if ([string]::IsNullOrWhiteSpace($env:MUSE_API_KEY)) {
    Write-Output 'MUSE_API_KEY 未配置'
} else {
    Write-Output 'MUSE_API_KEY 已配置；不显示内容'
}
```

已有 Key 直接复用，不打印值、长度片段或 Authorization。没有 Key 且在交互终端，脚本可使用隐藏输入；没有 Key 且 AI 在非交互环境执行时，应让本人通过私密配置/运行环境提供，再继续。不要求把 Key 发进聊天、提示词、命令行参数或项目文件。

收到实际联网验证或调用任务后，可进入这两个脚本所在目录检查鉴权和模型；仅阅读文档时不执行：

```powershell
python -B .\muse_cloud.py models
```

模型应包括 `muse-default`、`muse-image`、`muse-video`。200 仅说明模型查询可用；它不验证真实生成。若 401/403，先检查 Key/分组/权限；若模型查询成功但生成失败，保留原 RID、状态和错误码，不按“缺 Key”反复换凭据。

## 2. 可选调用器：一项需求创建一份项目

在持久目录固定一份 manifest 路径：

```powershell
$P = Join-Path $env:USERPROFILE 'MuseProjects\cup-lab\.muse\project.json'
python -B .\muse_project.py --manifest $P create --title '白瓷杯短片'
python -B .\muse_project.py --manifest $P status
```

create 会先 GET `/v1/muse/capabilities`，要求 muse-creative-v1 和所需能力均为 true，再以稳定项目身份创建绑定。创建项目不发模型提示词。成功 JSON 会有 `conversation.id`，格式 mcv-加48位小写hex。首次状态应为 pending_first_turn，版本 0/0。

如果 create 中断，在同一路径再次执行同一 create；调用器保留原创建身份，取回原绑定。不能删除 manifest 换一个身份试探。已有项目用 open/status 核对，命令只查询该绑定。能力未开放时会报 native_project_protocol_unavailable，停止原生项目模式，不自行把 messages 重放说成同一原生会话。

另一个独立任务换一份 manifest，例如 `MuseProjects\poster-b\.muse\project.json`；不是在同一 manifest 随意重置版本。其他 AI 会话接续同一创作时，带上这份绝对路径，使用原 Key，先 open/status。AI 聊天的新开与否不自动决定 Muse 新开与否。

## 3. 可选调用器：生图、指定图片修改、图生视频

以下每一条都是一件明确授权的新创作；RID 不能在别的项目复用。首次执行前先读 status，存在未解决轮次就先恢复原轮次。

```powershell
python -B .\muse_project.py --manifest $P image '白色桌面上的白瓷杯，柔和自然光，无文字或品牌' --n 1 --request-id cup-image-001
```

配套新版 image/edit 会按实际能力自动选择异步或同步；202 不算图片完成，异步只查原 turn 至真实 data。完成后保存输出 JSON。自动下载位置默认为 manifest 旁的 `outputs/<RID>/`；查看该轮 outputs 中的实际 output、SHA 和 result.data 中的实际 file_id。不要凭空填写 ID。

使用上一步真正返回的 file-ID 修改选定图片：

```powershell
# $FileID 从上一条成功 JSON 的实际 result.data[0].file_id 取得。
# 不把这里的说明文字或省略号当成 ID。
python -B .\muse_project.py --manifest $P edit '保留杯子、构图和光线，把背景改成浅灰色' --file-id $FileID --n 1 --request-id cup-edit-001
```

也可以用本机已经保存的实际图片路径；四种引用参数可以重复：

```powershell
python -B .\muse_project.py --manifest $P edit '保留两个参考图中分别指定的主体与色调' --reference $ImagePathA --reference $ImagePathB --n 1 --request-id cup-edit-002
```

`--reference` 为本地 PNG/JPEG/WebP/GIF；`--data-image` 为本地图片路径，脚本读取后编码为内联 data URL；`--file-id` 为当前 Key 可访问的图片 file-ID；`--image-url` 为符合校验的公共 HTTPS 图片。JSON 类引用不与 multipart 本地图混用；需要混合资产时先上传本地图并用同 Key 的 file-ID。参考最多 4 张，单图最多 10 MiB，总参考最多 24 MiB。

同一张本地图也可通过JSON内联提交，不把base64放入命令行：

```powershell
python -B .\muse_project.py --manifest $P edit '保留主体，背景改为浅灰色' --data-image $ActualImagePath --n 1 --request-id cup-edit-inline-001
```

这里的$ActualImagePath是实际图片文件路径；直接HTTP/Chat JSON才接受data URL字符串，CLI的--data-image不接data URL。

视频沿用同项目，但准确指定希望延续的那张图：

```powershell
# $SelectedFileID 是选定版本图片的真实 file-ID。
python -B .\muse_project.py --manifest $P video '延续参考图，固定机位，窗边光影缓慢移动，约4秒，无字幕' --file-id $SelectedFileID --request-id cup-video-001
python -B .\muse_project.py --manifest $P resume --request-id cup-video-001 --wait --timeout 900
```

video 创建只是取得原任务，不能立即作为成品交付。resume 只查原 turn/video 并下载完成结果；视频 ACK 不解除项目未完成轮次。上游未完成时继续查询原任务；不能再 POST 一次相同或新 RID 来加速。

视频修改在当前协议是新的提示词/图片参考生成；已有 MP4 只在原附件理解合同中使用，不是这里的生成参考。`seconds/size/seed` 不是可用硬参数。声音、配乐、人物和风格要求写入提示词，并保留人物/场景参考资产。相同会话可能有助于上下文延续，但不保证固定音色；需要固定音轨时应在生成之外单独保管并在后期明确合成。

## 4. 可选调用器的输出验收和资产关联

项目会记录输入引用 SHA、父 asset-ID、原 RID、turn/video/file-ID、输出路径与 SHA。修改图片时显式选择父文件；不要靠“上一张”“刚才那个”推断多图中的目标。独立新图仍可在同项目新起一轮；不同故事或不同客户则新建项目。

客户端检查下载体积及基础容器，生成图片支持下载大于参考限制的成品，但只有符合 10 MiB 参考限制的图片可再次原样引用。视频只检查 MP4 ftyp 头，不代表完整解码、时长、音轨或画面质量已验收。交付前应实际打开图片/视频、检查内容、时长、台词、音轨及是否符合需求。

已有输出文件没有匹配保存 SHA 时停止，不覆盖未知文件。核实后可对原操作指定新的输出目录重新 GET 下载：

```powershell
python -B .\muse_project.py --manifest $P resume --request-id cup-video-001 --output-dir $ReviewedOutputDirectory
```

输出目录变化只影响本地下载，不新建上游作品。不能以切换回执目录、删除 ledger 或更换 Key 消除未知投递保护。

## 5. 超时、未知投递与恢复

任意 HTTP 客户端均可查询原 turn/video，或带原 RID 做 operation GET。下表和命令中的 `resume` 是配套 Python 工具对这些查询的封装，不是协议前置条件；原生 HTTP 的显式恢复端点是 `POST /v1/muse/turns/{原turn}/recover`，仍须遵守原 ACK、工作区和授权限制。

| 现场 | 操作 |
|---|---|
| 已取得 turn/video-ID，仍 queued/running | resume 查询原 RID，必要时 --wait |
| HTTP 断开，没有 turn-ID | resume 使用原 RID，由服务器 operation GET 查回原轮次 |
| operation GET 404 | 保留 needs_reconciliation，交操作者核对；不 POST 探测 |
| upstream_auth_required | 站长恢复原上游登录，调用者保留原 RID 与回执 |
| upstream_identity_unverified | 站长恢复可被官网本次会话检查确认的assigned工作区；不把快照标志或邮箱当作证明 |
| upstream_workspace_changed | 当前工作区与原项目不同；恢复原工作区或另行核对迁移，不新开SID冒充续接 |
| revision conflict / gateway busy | 核对原项目及其他调用器，不直接加版本或重发 |
| unknown 且有原 ACK，明确要求恢复原结果 | 对原 RID 使用一次显式 --recover |
| 缺原 ACK / 原工作区改变 | 停止；不能猜 SID 或换工作区重新创作冒充恢复 |

默认恢复命令：

```powershell
python -B .\muse_project.py --manifest $P resume --request-id cup-video-001 --wait --timeout 900
```

只有明确要恢复该原轮次时增加 `--recover`：

```powershell
python -B .\muse_project.py --manifest $P resume --request-id cup-video-001 --recover --wait --timeout 900
```

该参数最多发送一次原 turn 的 recover 控制请求，随后 GET；不会增加 Generate 或新的聊天提示词。底层可能建立/唤醒原执行连接，不等于所有上游网络请求都为 GET。若原轮次仍运行、原 ACK 不可用或恢复失败，保留状态，不自动再次 recover。

报障只提供时间及时区、端点、原 RID、mcv/turn/video-ID、HTTP状态、固定错误码和本地状态；不要发送 Key、Cookie、Authorization 或原始凭据文件。manifest 可能含私人提示词和资产路径，分享前也应脱敏。

## 6. 已有理解接口及预上传

本协议不改变旧 `muse-default` 文字/附件理解和文件上传 HTTP 合同，完整请求格式见下方输入输出合同；以下为可选脚本写法：

```powershell
python -B .\muse_cloud.py chat '只回复 OK'
python -B .\muse_cloud.py upload $ActualImagePath --purpose vision
python -B .\muse_cloud.py chat-json $ReviewedChatRequestJson
```

upload 返回的真实 file-ID 可用于后续同 Key 参考。PDF、WAV/MP3、MP4 的理解使用既有 Chat 附件 JSON/文件规范；当前高级模块默认单个非图片附件上限 1 MiB。完整格式和十个业务端点见[输入输出合同](advanced-inputs.md)（Skill包内为references/inputs.md）。此处不把附件格式接受、上传成功或模型清单当作“内容理解已验收”。项目 chat 绑定、工具调用、独立 TTS 和原生视频硬参数均未由这次协议增加。

## 7. 接续工作需要保存的关联

任意应用都应保留原入口/权限域、项目身份、mcv、版本、原 RID 与原请求指纹、未完成状态、turn/video/file-ID、资产及 SHA。凭据由独立私密配置提供，不嵌入项目记录。跨设备或更换 HTTP 客户端时继续使用原关联和原回执；新设备不是再次创作的理由。

使用附带 Python 调用器时，这些关联由项目 manifest、同用户默认 canonical receipt 目录和下载目录保存；manifest 是工具实现，不是协议规定的文件格式。需要完整保留这些文件，不能通过删除 manifest、回执或锁来绕过未知状态。文件锁残留应先核对原进程/请求状态，调用器不会自动删锁。

更多字段与错误语义见[项目协议](advanced-protocol.md)；部署者的上线与回退见独立的 `advanced-setup.md`，调用者 Skill 包不包含生产管理配置。本功能是个人授权账户的非官方适配，不承诺扩展官方额度、地区权益或会话有效期。
