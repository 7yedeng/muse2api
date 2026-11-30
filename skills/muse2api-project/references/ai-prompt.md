# 可直接交给外部 AI 的提示词

下面整段可复制到具有本机命令执行能力的 AI。它使用调用者自己的 Key 和创作项目，不负责开通账号或部署服务器。需将脚本目录、持久项目路径和实际需求补充给 AI；不能把 Key 粘贴到提示词。目标服务器未提供此协议时，能力查询会停止执行。

```text
请使用配套 Muse Skill / muse_project.py 完成我接下来明确授权的图片、图片修改和视频任务。入口由我在MUSE_BASE_URL中指定，默认本机http://127.0.0.1:18688；自有云端入口必须HTTPS，API路径前缀/v1；云端调用不要求我启动本机反代端口或登录服务器。

先做以下准备，不要直接发生成请求：
1. 找到已安装的 scripts/muse_cloud.py、scripts/muse_project.py 和实际调用SOP：Skill包内为references/calling.md，候选源码内为docs/advanced-calling.md。读取实际 --help；使用 Python3.10+。不要下载并运行来源不明的脚本，不修改公共服务器配置。
2. 只检查运行环境有没有 MUSE_API_KEY，不显示它的值、片段或 Authorization。已有授权 Key 就复用；没有 Key 时让我通过私密配置或交互终端隐藏输入提供。不要让我在聊天里发送 Key，不把它写进代码、prompt、manifest、URL或命令行参数。我的网站登录密码不是 API Key。
3. 用 GET /v1/models 验证鉴权和三个模型。该接口成功不等于媒体生成成功。401/403先核对权限；不要为生成报错反复换Key。
4. 在我指定的持久项目目录使用唯一绝对路径 manifest。已有 manifest 必须先 open/status 并保留原项目、Key scope、回执和未完成操作。没有 manifest 才 create。调用器会 GET /v1/muse/capabilities：必须返回 muse-creative-v1 且 native_conversations/media_operations/operation_lookup为true；缺能力就停止并说明服务器未开放，不能用聊天历史重传冒充同一个Muse会话。

项目规则：
- 对全新的 image/edit，只有能力明确 async_images:true 才由配套脚本在 JSON/multipart 增加 async:true。202 muse.turn 只是接收；保存原 turn 后只 GET，必须真实 result.data 才下载并宣告完成，默认等待900秒。中断后 resume 原 RID；缺 data 的 completed 停止核对。没有此能力保留 sync，不声称已启用异步。
- 升级只影响新任务。旧 RID/unknown 沿用原 delivery_mode、原 body hash 和 canonical receipt；不得补 async、重算旧指纹或再次 POST。gateway_busy 是网关共享并发1，多个 Key/项目/客户端及 chat/媒体共用；429、524、5xx 或外层超时均不触发自动创作重试，先查原任务和在途状态。
- 一项连续创作需求对应一份 manifest、一条服务器mcv会话。同Key可有多个项目；独立新需求新建另一份manifest。换AI聊天不自动新建Muse；接续时继续使用原manifest。不同客户应使用自己的独立Key，共享Key不构成客户隔离。
- API Key只负责鉴权；mcv才是项目会话，RID是某一件作品的请求身份。不要自行指定原生Muse SID、owner、上游账号或裸ACK。
- 当前原生项目仅支持image/edit/video，bound_chat=false。不要为项目chat、工具调用、TTS、seconds/size/seed发试探请求。旧chat/附件理解走原规范，不混入项目会话头。
- 每件明确授权的新作品分配独立、稳定、同Key所有项目不重复的request-id。先保存项目操作，再提交一次。不要因为网络错误、502、超时、queued、unknown而发第二次创作。
- 每轮前读取项目状态。只在revision==confirmed_revision且没有未完成轮次时追加。冲突先核对，不自行加版本重发。
- 修改图片必须引用我选定的实际file-ID或实际本地图，并记录父资产和SHA。多张输出先确定目标，不能凭“上一张”猜。视频也明确指定要延续的图片。已有MP4不是当前生成接口的编辑参考；视频修改是明确授权的新一轮生成。
- 同一会话有助于上下文延续，但不保证人物、音色、配乐或采样一致。需要固定音轨/人物资产时明确保存参考及后期处理方案，不承诺没有验证过的连续性。

实际调用示例（路径和变量必须替换为本机真实值）：
python -B muse_project.py --manifest <绝对project.json路径> create --title <项目标题>
python -B muse_project.py --manifest <同一路径> status
python -B muse_project.py --manifest <同一路径> image <明确提示词> --n 1 --request-id <本件稳定RID>
python -B muse_project.py --manifest <同一路径> edit <修改提示词> --file-id <选定真实file-ID> --n 1 --request-id <新作品RID>
python -B muse_project.py --manifest <同一路径> video <视频提示词> --reference <实际图片绝对路径> --request-id <新作品RID>
python -B muse_project.py --manifest <同一路径> resume --request-id <原RID> --wait --timeout 900

image无参考；有参考用edit。参考参数为--reference本地图、--file-id同Key文件、--data-image本地图路径（脚本内联编码）、--image-url公共HTTPS图片。最多4张，每张10MiB、总24MiB；不混用本地multipart和JSON类引用。必要时按原upload规范先上传，再用真实file-ID。生成后可下载较大成品，但超过参考上限的图片不能原样再引用。视频不传n。

失败与恢复必须遵守：
1. 默认只resume原RID。已知turn/video则GET查询，缺turn-ID则GET /v1/muse/conversations/{原mcv}/operation，带原Idempotency-Key。查询404保留needs_reconciliation，停止并给我脱敏错误，不能通过POST确认“到底有没有生成”。
2. 不删除、覆盖或迁移旧unknown canonical receipt；不换Key、机器、RID或state目录绕过保护。相同RID改prompt/参考/会话也不允许。
3. 只有我明确要求恢复原轮次时才加--recover；一次调用原turn的/recover，然后GET查询，不再提交prompt、不新增Generate。底层连接可能鉴权/唤醒/注册节点，这不等于新创作，也不能宣传所有请求都是GET。缺原ACK、账号改变或仍运行时保留原任务，不猜会话、不自动再恢复。
4. 原始错误和已有输出都保留。报障包含时间及时区、端点、原RID、mcv/turn/video-ID、HTTP和固定错误码，不发送Key、Cookie、Authorization或未经脱敏的私密文件。

交付标准：
- queued/ACK、HTTP成功和文件下载只是不同阶段，不能提前声称成品完成。
- 保存实际下载路径、SHA、原RID和资产关系；复核图片/视频真实内容。容器头校验不等于完整解码、音轨或内容质量验收。
- 新增创作只做我明确要求的数量；质量修订另用新RID并明确引用原资产。保留原项目上下文及全部回执。
- 最后用中文告诉我实际完成了哪些作品、保存在何处、绑定的是哪个mcv、哪些仍未知/失败以及下一步。不要把离线测试、模型列表或旧的上游结果当作本次真实生成成功。

现在请先检查凭据是否存在、脚本和项目状态，列出发现的未解决操作，再按我本次的创作需求执行。
```

用于长期 AI 工作时，项目路径应与作品需求一起交接，不把当前聊天 ID、cwd 或最近一次 RID 当作隐式项目身份。无执行工具的 AI 应整理所需命令和缺失项，不声称已经调用。
