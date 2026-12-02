---
name: muse2api-project
description: 使用自己的 Muse 兼容 API Base URL 和 Key，通过 HTTP 持续绑定创作项目，完成生图、指定图片编辑、图生视频与原任务恢复。
---

# Muse 原生创作项目

使用调用者已配置的 Base URL 和独立 API Key，任意 HTTP 客户端均可接入；Python 脚本、Skill 和本地 manifest 是可选工具。云端调用无需 SSH、本机网关端口、自己的域名或 Muse 网页登录。先读[调用SOP](references/calling.md)，需要参数与端点时读[协议](references/protocol.md)，附件格式读[输入输出合同](references/inputs.md)。

- 准备阶段离线检查入口、凭据配置是否存在，以及已有项目与回执；不显示 Key、片段或 Authorization，不自动运行联网示例。选择配套脚本时显式设置 `MUSE_BASE_URL` 和 `MUSE_API_KEY`；脚本只用 Python3.10+ 标准库，其本机18688默认值不是云端站点。脚本拒绝 URL 凭据、query、fragment 和远程明文 HTTP，不跟随重定向。凭据放私密配置或交互终端隐藏输入，不放 URL、prompt 或命令行参数。
- 实际查询或创作任务先 GET capabilities，确认 muse-creative-v1 与需要的能力；models 成功不证明生成。能力不符停止，不用旧 chat 历史冒充原生 SID。不同客户使用独立受信边缘 Key；默认单用户网关共享 Key 不构成客户隔离。
- 一项连续需求绑定一个 mcv，由应用数据库、KV 或文件保存关联；同 Key 可有多个项目，更换 AI 聊天不自动新建 Muse 项目。独立新需求才创建新项目，接续原需求先 GET 原会话状态。选择 Python 调用器时才使用固定绝对 manifest 路径，以及 open/status/create 命令。
- Key负责权限，mcv负责会话，RID负责一次作品。每件授权新作品独立RID，所有项目不复用；同一项目image/edit/video持续绑定工作区/SID。修改图片或图生视频必须选择真实file-ID或图片，保留SHA与父资产；不只说“上一张”。
- 按调用 SOP 的 HTTP 端点创建和读取媒体。可选 `scripts/muse_project.py` 封装项目媒体，`scripts/muse_cloud.py` 封装 models、chat/附件理解、upload 和 file。当前 bound_chat=false。不要把生成要求放进旧 chat 绕过媒体回执，也不要把音频/PDF/MP4当生成参考。
- 视频 ACK 不是成品。默认只 GET 原 turn/video；缺 turn-ID 时用原 mcv/RID 做 operation GET。unknown、断线、502 或等待中断后不换 RID/Key/机器/账本补发；404 不证明未生成。仅在明确恢复原 ACK 时 POST 原 turn/recover，随后 GET，不发新提示词；配套调用器对应 resume 与显式 --recover。
- 目标声明 relay_billing.version=2 时，402按独立 billing.state 处理：measurement_pending 等服务方核计量；payment_pending 仅在调用者费用授权内补足后查询原任务。保留原mcv/RID/turn及billing.request_id，不重新生成；reserve不是最高消费或时长上限。详见[收费中转状态](references/protocol.md#可选收费中转的能力与状态)。
- 保存原入口/权限域、mcv、版本、RID、原请求与回执、文件和 SHA；选择配套脚本时同时保留 canonical receipt 与 manifest。旧兼容模式有独立任务/账本，不迁移或重做旧 unknown；换 Key 不自动继承旧资源，安装新 Skill 不是补发授权。
- SDK校验fresh认证工作区及实际lease，追加前核原SID/ACK；工作区变更/锚点丢失时停止。VMID不是官方AccountID，IdentityVerified邮箱标志不被伪造。上下文、人物与音色不是永久或固定保证。

只执行用户要求的数量，下载后实际查看内容、时长与音轨；基础容器检查不等于完整解码/质量通过。报告真实状态、原RID/资源ID、输出路径及SHA。API适配不增加官方账号权益。

交给另一个AI时可使用[完整提示词](references/ai-prompt.md)。服务器安装/授权见仓库`docs/advanced-setup.md`，普通云端调用无需SSH或网页登录。

在克隆仓库的本人本机环境，可使用仓库scripts/project.py读取既有私密配置的API Key并固定调用loopback，无需把Key复制到聊天。安装的独立Skill若没有该仓库入口，仍用自己的MUSE_API_KEY和明确授权的MUSE_BASE_URL。

## 图片异步接收与共享繁忙

异步图片以目标入口的实际 capability 为准。全新 image/edit 只有在能力明确 async_images:true 时才提交 async:true，先接收 202 muse.turn，再只 GET 原 turn，取得真实 result.data 后下载；可选调用器默认最多等待 900 秒。无此能力保留原同步模式，不伪装异步。能力声明不代替该账号的实际生成与媒体验收。

旧 RID、旧 unknown 和 canonical receipt 保留原模式与原 hash，不补 async、不换 ID 或账本再 POST。`gateway_busy` 表示所绑定上游账号的执行槽繁忙；单账号默认并发 1，chat/媒体及多个 Key/项目/客户端共享该账号执行槽；外层超时后原执行可能仍在进行。429、524 或等待中断后先恢复原操作，不自动重试创作 POST。完整响应和边界见协议中的“图片异步接收与原任务查询”。
