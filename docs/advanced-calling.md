# 高级创作项目调用 SOP

使用自己已授权的高级网关；先按advanced-setup.md完成服务器安装或取得自己的云端Key。旧兼容模式不具备这些控制端点，能力握手不符会停止。


2026-12-01 异步图片客户端增量已通过本机离线回归，目标服务器是否已部署仍需现场确认。全新 image/edit 在能力明确 async_images:true 时自动提交 async:true，先接收 202 muse.turn，再只 GET 原 turn，取得真实 result.data 后下载；命令默认最多等待 900 秒。无此能力保留原同步模式，不伪装异步。

旧 RID、旧 unknown 和 canonical receipt 保留原模式与原 hash，不补 async、不换 ID 或账本再 POST。`gateway_busy` 是网关共享并发 1，chat/媒体、多个 Key/项目/客户端共用执行槽；外层超时后原执行可能仍在进行。429、524 或等待中断后先恢复原操作，不自动重试创作 POST。完整响应和边界见协议中的“图片异步接收与原任务查询”。

## 1. 调用者准备

需要 Python 3.10+ 和配套 `skills/muse2api-project/scripts/muse_cloud.py`、`muse_project.py`。脚本只用Python标准库；设置`MUSE_BASE_URL`为自己的HTTPS入口，默认本机`http://127.0.0.1:18688`，可带/v1；远程明文HTTP、URL凭据和跨域重定向会拒绝。使用自己实例的Key，或受信中转给该调用者签发的独立Muse Key；登录网站的密码、Meta 邮箱验证码和 API Key 是不同凭据。仅调用云端时不需要本机反代端口，也不需要服务器 SSH。

先检查当前进程有没有 Key，只输出是否存在：

```powershell
if ([string]::IsNullOrWhiteSpace($env:MUSE_API_KEY)) {
    Write-Output 'MUSE_API_KEY 未配置'
} else {
    Write-Output 'MUSE_API_KEY 已配置；不显示内容'
}
```

已有 Key 直接复用，不打印值、长度片段或 Authorization。没有 Key 且在交互终端，脚本可使用隐藏输入；没有 Key 且 AI 在非交互环境执行时，应让本人通过私密配置/运行环境提供，再继续。不要求把 Key 发进聊天、提示词、命令行参数或项目文件。

进入这两个脚本所在目录，先查鉴权和模型：

```powershell
python -B .\muse_cloud.py models
```

模型应包括 `muse-default`、`muse-image`、`muse-video`。200 仅说明模型查询可用；它不验证真实生成。若 401/403，先检查 Key/分组/权限；若模型查询成功但生成失败，保留原 RID、状态和错误码，不按“缺 Key”反复换凭据。

## 2. 一项需求创建一份项目

在持久目录固定一份 manifest 路径：

```powershell
$P = Join-Path $env:USERPROFILE 'MuseProjects\cup-lab\.muse\project.json'
python -B .\muse_project.py --manifest $P create --title '白瓷杯短片'
python -B .\muse_project.py --manifest $P status
```

create 会先 GET `/v1/muse/capabilities`，要求 muse-creative-v1 和所需能力均为 true，再以稳定项目身份创建绑定。创建项目不发模型提示词。成功 JSON 会有 `conversation.id`，格式 mcv-加48位小写hex。首次状态应为 pending_first_turn，版本 0/0。

如果 create 中断，在同一路径再次执行同一 create；调用器保留原创建身份，取回原绑定。不能删除 manifest 换一个身份试探。已有项目用 open/status 核对，命令只查询该绑定。能力未开放时会报 native_project_protocol_unavailable，停止原生项目模式，不自行把 messages 重放说成同一原生会话。

另一个独立任务换一份 manifest，例如 `MuseProjects\poster-b\.muse\project.json`；不是在同一 manifest 随意重置版本。其他 AI 会话接续同一创作时，带上这份绝对路径，使用原 Key，先 open/status。AI 聊天的新开与否不自动决定 Muse 新开与否。

## 3. 生图、指定图片修改、图生视频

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

## 4. 输出验收和资产关联

项目会记录输入引用 SHA、父 asset-ID、原 RID、turn/video/file-ID、输出路径与 SHA。修改图片时显式选择父文件；不要靠“上一张”“刚才那个”推断多图中的目标。独立新图仍可在同项目新起一轮；不同故事或不同客户则新建项目。

客户端检查下载体积及基础容器，生成图片支持下载大于参考限制的成品，但只有符合 10 MiB 参考限制的图片可再次原样引用。视频只检查 MP4 ftyp 头，不代表完整解码、时长、音轨或画面质量已验收。交付前应实际打开图片/视频、检查内容、时长、台词、音轨及是否符合需求。

已有输出文件没有匹配保存 SHA 时停止，不覆盖未知文件。核实后可对原操作指定新的输出目录重新 GET 下载：

```powershell
python -B .\muse_project.py --manifest $P resume --request-id cup-video-001 --output-dir $ReviewedOutputDirectory
```

输出目录变化只影响本地下载，不新建上游作品。不能以切换回执目录、删除 ledger 或更换 Key 消除未知投递保护。

## 5. 超时、未知投递与恢复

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

本协议不改变旧 `muse-default` 文字/附件理解调用：

```powershell
python -B .\muse_cloud.py chat '只回复 OK'
python -B .\muse_cloud.py upload $ActualImagePath --purpose vision
python -B .\muse_cloud.py chat-json $ReviewedChatRequestJson
```

upload 返回的真实 file-ID 可用于后续同 Key 参考。PDF、WAV/MP3、MP4 的理解使用既有 Chat 附件 JSON/文件规范；当前高级模块默认单个非图片附件上限 1 MiB。完整格式和十个业务端点见[输入输出合同](advanced-inputs.md)（Skill包内为references/inputs.md）。此处不把附件格式接受、上传成功或模型清单当作“内容理解已验收”。项目 chat 绑定、工具调用、独立 TTS 和原生视频硬参数均未由这次协议增加。

## 7. 继续工作需要带走的内容

保留项目 manifest、同用户默认 canonical receipt 目录、已经下载的资产与 SHA，以及这份 SOP。manifest 中没有 Key；跨设备仍需通过私密方式给同一调用者配置凭据，且需要完整保留原任务回执。新设备不是再次创作的理由。文件锁残留需要先核对原进程/请求状态再处理，调用器不会自动删锁。

更多字段与错误语义见同目录 `advanced-protocol.md`（Skill包内为`references/protocol.md`）；站长上线与回退见独立交付的 `advanced-setup.md`，调用者 Skill 包不包含生产管理配置。本功能是个人授权账户的非官方适配，不承诺扩展官方额度、地区权益或会话有效期。


## 本人本机实例的免复制Key入口

如果在仓库中维护自己的高级实例，可在仓库根用`python scripts/project.py --manifest <固定绝对路径> ...`替代上面的muse_project.py。该入口只从自己的私密配置取MUSE2API_API_KEY，在内存提供给客户端，固定调用127.0.0.1:18688，不采用外部Base URL，不打印Key或读取浏览器。支持--config指定自己的配置文件。对外客户使用通用MUSE_BASE_URL/MUSE_API_KEY入口，不分发服务端.env。
