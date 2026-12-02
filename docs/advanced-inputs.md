# 高级网关：输入、输出和业务端点

本文对应仓库 `advanced/gateway`，不是旧轻量兼容 App，也不是 Meta 官方 API 合同。先按安装文档运行自己的高级实例；通用 Skill 从自己的 `MUSE_BASE_URL` 与 `MUSE_API_KEY` 调用。以下格式由离线协议、容器和 HTTP 测试覆盖，不代表任何新账号、地区或内容理解质量已经通过真实上游验收。

## 理解与生成的区别

| 用途 | 接受的输入 | 输出或限制 |
|---|---|---|
| Chat 理解 | 文字、PNG/JPEG/WebP/GIF、WAV/MP3、PDF、MP4 | 文字 JSON 或缓冲 SSE；附件可能遗漏或误识别 |
| 文生图 | 文字，可加图片参考 | 图片 file-ID、鉴权 URL 或 `b64_json` |
| 图片编辑 | 文字，至少一张图片参考 | 新图片；显式指定希望修改的父资产 |
| 文生视频／图生视频 | 文字，可加图片参考 | 异步 video-ID，完成后鉴权下载 MP4 |

音频、PDF 和已有 MP4 可用于理解，不能作为图片／视频生成参考。独立 TTS、固定 voice-ID、标准 tools/tool_calls、项目 bound_chat，以及原生 seconds/size/seed 没有开放。提示词中的声音、尺寸和时长是软要求，应检查实际产物。原生项目会话不保证人物、配乐或声线完全一致。

## Chat 的文字与附件

请求只接受 `model`、`messages`、`stream`，模型为 `muse-default`。角色可为 system/developer/user/assistant，最多 64 条，最后一条必须是 user。附件放在 user 的 content 数组中；同一条消息可混合文字、图片和非图片附件。不要把本地文件路径填进 URL。

- 图片：每张最多 10 MiB，最大边 16384，最多 6400 万像素。
- WAV、MP3、PDF、MP4：每件最多 1 MiB；验证 MIME 与实际容器，扩展名不替代校验。
- 混合引用合计最多 4 件、24 MiB；JSON／multipart HTTP 请求上限 36 MiB。
- 每个内容块只选一种来源：内联字节、当前 Key 的 file-ID，或允许的公网 HTTPS URL。

在 Skill 的 scripts 目录执行：

```powershell
python -B .\muse_cloud.py chat '只回复 OK'
python -B .\muse_cloud.py upload $ActualImagePath --purpose vision
python -B .\muse_cloud.py upload $ActualAudioPath --purpose user_data
python -B .\muse_cloud.py upload $ActualPdfPath --purpose assistants
python -B .\muse_cloud.py upload $ActualMp4Path --purpose user_data
```

图片 purpose 可为 vision/user_data/assistants；非图片为 user_data/assistants。上传成功只表示资源入库；必须让 Chat 实际处理附件，再对照原件验收。file-ID 只在原入口与授权范围内使用；切换 Key 或实例不自动迁移文件。

以下 JSON 是结构示例，`file-<真实ID>` 必须替换为 upload 返回值；按本次需要删除不使用的块，再保存成 UTF-8 JSON 文件：

```json
{
  "model": "muse-default",
  "messages": [{
    "role": "user",
    "content": [
      {"type": "text", "text": "分别概括图片、录音、PDF 和视频，指出不确定之处。"},
      {"type": "image_url", "image_url": {"url": "file-<真实图片ID>"}},
      {"type": "input_audio", "input_audio": {"file_id": "file-<真实录音ID>"}},
      {"type": "file", "file": {"file_id": "file-<真实PDF ID>"}},
      {"type": "video_url", "video_url": {"url": "file-<真实MP4 ID>"}}
    ]
  }],
  "stream": false
}
```

```powershell
python -B .\muse_cloud.py chat-json $ReviewedChatRequestJson
```

内联来源可使用以下块，base64 必须来自真实文件，不含省略号或占位符：

| 类型 | content 块 |
|---|---|
| 图片 | `{"type":"image_url","image_url":{"url":"data:image/png;base64,<真实base64>"}}` |
| MP3 | `{"type":"input_audio","input_audio":{"data":"<真实原始base64>","format":"mp3"}}` |
| WAV | 与 MP3 相同，format 改为 wav |
| PDF | `{"type":"file","file":{"filename":"document.pdf","file_data":"data:application/pdf;base64,<真实base64>"}}` |
| MP4 | `{"type":"video_url","video_url":{"url":"data:video/mp4;base64,<真实base64>"}}` |

公网来源分别放入 image_url.url、input_audio.url、file.file_url、video_url.url；只允许 HTTPS 的 443 端口，通过 DNS／IP／跳转和体积检查。内网、回环、云元数据及特殊保留地址拒绝，不能用 URL 访问操作者本机文件。非图片公网 URL 没有在此公开模块进行真实上游端到端验收，优先使用内联或 file-ID；不要因 schema 接受就称为已通过内容理解。

stream=false 返回 Chat Completions JSON；true 使用缓冲 SSE：可能先出现保活注释，完成后返回文本与结束事件、`[DONE]`，不是逐 token 上游直播。失败时保留固定错误码；不得把中间进度当作最终回答。

## 图片和视频生成

需要连续创作时优先使用 `muse_project.py`，按项目创建→状态检查→image/edit/video→resume 的顺序执行，详见调用 SOP。这个客户端自动加入 mcv、RID 和版本控制，不必手写协议头。相同项目在原工作区和 SID 内延续；修改时明确选择父 file-ID，不依赖“上一张”指代。

媒体 JSON 字段为 `model`、`prompt`、图片的可选 `n`／`response_format`，以及可选 `image_url`、`image_urls` 或 `input_reference`。图像 n 为 1—4，response_format 为 url 或 b64_json。视频不接受 n／response_format。图片参考支持本地 multipart、data URL、同 Key file-ID 或公共 HTTPS；不能把 multipart 本地图和 JSON 引用混在一个请求中，先 upload 再统一 file-ID。

图片默认 url，结果 data 中有真实 file_id 及下载 URL；请求 b64_json 时仍保留可追踪的资源归属。下载 URL 需要同一入口和 Key。视频 POST 返回 202 与 queued 只代表接收，随后 GET 原 video-ID；只有 completed 且完整 MP4 下载成功才达到技术交付，仍需查看画面、时长和音轨。查询／下载不增加创作请求。

媒体 POST 必须稳定携带原 Idempotency-Key／X-Request-ID。断线、502、unknown、超时或重启后只恢复原操作，不能换 RID、Key、机器或 ledger 补发。旧轻量模式的媒体 ID 不与高级模式通用。

## 业务端点

以下路径都拼在自己的 origin 后，且需要 `Authorization: Bearer <自己的Key>`。所有权与下载使用相同权限范围；模型清单成功不证明上游生成成功。

| 方法 | 路径 | 结果 |
|---|---|---|
| GET | `/v1/models` | muse-default、muse-image、muse-video 别名 |
| POST | `/v1/chat/completions` | 文字和上述附件理解 |
| POST | `/v1/files` | multipart 文件上传 |
| GET | `/v1/files/{id}` | 原文件元信息 |
| GET | `/v1/files/{id}/content` | 原文件鉴权下载 |
| POST | `/v1/images/generations` | 图片生成；native 项目且 async_images=true 时可异步接收 |
| POST | `/v1/images/edits` | 指定图片参考编辑；同样支持能力握手后的 native 异步 |
| POST | `/v1/videos` | 异步视频任务 |
| GET | `/v1/videos/{id}` | 原视频任务状态 |
| GET | `/v1/videos/{id}/content` | 原完成视频下载 |

项目控制的 capabilities、conversation、turn、operation 和 recover 端点另见协议文档。绑定后的 image/edit/video 仍使用上述媒体端点，带项目头；Chat 当前不绑定原生创作项目。登录／setup 仅本机管理，不通过公网业务入口开放。

本地脚本支持 `file meta <ID>`、`file download <ID> --output <路径>` 和 `video status/wait/download`。完整下载检查与 SHA 防覆盖属于传输验收；容器通过不等于音视频完整解码或语义质量通过。报障提供时间、端点、原 RID／资源 ID、HTTP 状态和固定错误码，禁止发送 Key、Cookie、Authorization 或原始凭据文件。

图片异步是高级原生项目的可选增量：实际能力 async_images:true 时，同一 native 项目中的全新 image/edit 操作可加 async:true（JSON布尔值/multipart文本true），接收202后只GET原turn至result.data再下载，无需为每张图片另建项目。legacy 图片仍使用其原合同；旧unknown不补发，视频不使用该字段。完整流程见 [项目协议](advanced-protocol.md)。
