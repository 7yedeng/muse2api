---
name: muse2api-project
description: 使用自己的 Muse 高级网关 Base URL 和 Key，持续绑定创作项目，完成生图、指定图片编辑、图生视频与原任务恢复。
---

# Muse 原生创作项目

先读[调用SOP](references/calling.md)，需要参数与端点时读[协议](references/protocol.md)，附件格式读[输入输出合同](references/inputs.md)。`scripts/muse_project.py`只用Python3.10+标准库；服务器须支持muse-creative-v1。

- 先检查`MUSE_API_KEY`是否存在，不回显内容；缺少时由本人在私密环境或交互终端隐藏输入。`MUSE_BASE_URL`默认本机18688，也可设置自己授权的HTTPS域名，可带/v1。拒绝URL凭据、query、fragment和远程明文HTTP；不跟随重定向。
- 使用固定绝对manifest路径，一项需求一个项目。已有项目先open/status；新需求create分配mcv。能力不符停止，不用旧chat历史冒充原生SID。不同客户使用独立受信边缘Key；默认网关只有单用户权限范围。
- Key负责权限，mcv负责会话，RID负责一次作品。每件授权新作品独立RID，所有项目不复用；同一项目image/edit/video持续绑定工作区/SID。修改图片或图生视频必须选择真实file-ID或图片，保留SHA与父资产；不只说“上一张”。
- 用`scripts/muse_project.py`创建媒体；`scripts/muse_cloud.py`用于models、chat/附件理解、upload和file。当前bound_chat=false。不要把生成要求放进旧chat绕过媒体回执，也不要把音频/PDF/MP4当生成参考。
- 视频ACK不是成品。resume默认只GET原turn/video；缺turn-ID以原RID查operation。unknown、断线、502、Ctrl+C后不换RID/Key/机器/账本补发；404不证明未生成。只在明确恢复原ACK时加--recover，不发新提示词。
- 保存默认canonical receipt、manifest、文件和SHA。旧兼容模式有独立任务/账本；不迁移或重做旧unknown。默认目录以外的旧回执也要自行保留，安装新Skill不是补发授权。
- SDK校验fresh认证工作区及实际lease，追加前核原SID/ACK；工作区变更/锚点丢失时停止。VMID不是官方AccountID，IdentityVerified邮箱标志不被伪造。上下文、人物与音色不是永久或固定保证。

只执行用户要求的数量，下载后实际查看内容、时长与音轨；基础容器检查不等于完整解码/质量通过。报告真实状态、原RID/资源ID、输出路径及SHA。API适配不增加官方账号权益。

交给另一个AI时可使用[完整提示词](references/ai-prompt.md)。服务器安装/授权见仓库`docs/advanced-setup.md`，普通云端调用无需SSH或网页登录。

在克隆仓库的本人本机环境，可使用仓库scripts/project.py读取既有私密配置的API Key并固定调用loopback，无需把Key复制到聊天。安装的独立Skill若没有该仓库入口，仍用自己的MUSE_API_KEY和明确授权的MUSE_BASE_URL。

## 图片异步接收与共享繁忙

2026-12-01 异步图片客户端增量已通过本机离线回归，目标服务器是否已部署仍需现场确认。全新 image/edit 在能力明确 async_images:true 时自动提交 async:true，先接收 202 muse.turn，再只 GET 原 turn，取得真实 result.data 后下载；命令默认最多等待 900 秒。无此能力保留原同步模式，不伪装异步。

旧 RID、旧 unknown 和 canonical receipt 保留原模式与原 hash，不补 async、不换 ID 或账本再 POST。`gateway_busy` 表示所绑定上游账号的执行槽繁忙；单账号默认并发 1，chat/媒体及多个 Key/项目/客户端共享该账号执行槽；外层超时后原执行可能仍在进行。429、524 或等待中断后先恢复原操作，不自动重试创作 POST。完整响应和边界见协议中的“图片异步接收与原任务查询”。
