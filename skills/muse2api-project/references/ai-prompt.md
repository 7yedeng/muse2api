# 可直接交给外部 AI 的提示词

下面整段可复制给具有 HTTP 调用能力的 AI，使用调用者配置的兼容入口、自己的 Key 和创作项目。Python 脚本和 Skill 是可选工具，不负责开通账号或部署服务器。提供实际需求和项目状态存储位置；只有选择脚本时才补充脚本目录和 manifest 路径，不能把 Key 粘贴到提示词。准备阶段只做离线检查；示例不自动执行。

```text
请使用任意 HTTP 客户端完成我接下来明确授权的 Muse 图片、图片修改和视频任务。入口只采用我配置的 base_url 和 API Key，须为满足 muse-creative-v1 能力的兼容实现；不猜测某个站点，不依赖博客包、特定服务器或本机端口。Python / Skill / muse_project.py 是可选工具，若选择脚本则由 MUSE_BASE_URL 指定目标；不要把脚本的本机默认值当作云端地址。

先做以下离线准备，不发送 HTTP 请求：
1. 阅读实际调用SOP：Skill包内为references/calling.md，源码内为docs/advanced-calling.md。检查调用者是否已配置 base_url，以及当前应用准备怎样保存项目关联。选择配套脚本时再检查 scripts/muse_cloud.py、scripts/muse_project.py、实际 --help 和 Python3.10+；不下载运行来源不明的脚本，不修改服务器配置。
2. 只检查凭据配置是否存在，不显示值、片段或 Authorization；配套脚本对应 MUSE_API_KEY。已有授权 Key 就复用；没有 Key 时让我通过私密配置或交互终端隐藏输入提供。不要让我在聊天里发送 Key，不把它写进代码、prompt、项目记录、URL或命令行参数。网站登录密码不是 API Key。
3. 读取已经保存的项目记录和回执，列出原 mcv、RID、版本与未解决状态；此时不运行会联网的 open/status/create/models 命令。关联可存入应用数据库、KV 或文件；选择 Python 调用器时才使用固定 manifest 路径，保留原权限域和全部回执。
4. 只有我明确给出联网验证、查询或创作任务后才发送相应请求。真实调用先 GET /v1/muse/capabilities：必须为 muse-creative-v1 且所需能力为 true；缺能力就停止，不重传聊天历史冒充原生会话。GET /v1/models 可用于已授权的鉴权检查，成功不等于媒体生成成功；401/403先核对权限，不为生成报错反复换Key。只有明确的新需求需要新项目时才 create，它是0模型调用，但仍是真实控制请求。

项目规则：
- 对全新的 image/edit，只有能力明确 async_images:true 才在 JSON/multipart 增加 async:true。202 muse.turn 只是接收；保存原 turn 后只 GET，必须真实 result.data 才下载并宣告完成。配套脚本默认等待900秒；其他客户端自行管理等待，中断后也只接续原 turn/operation。缺 data 的 completed 停止核对；没有此能力保留 sync，不声称已启用异步。
- 升级只影响新任务。旧 RID/unknown 沿用原 delivery_mode、原 body hash 和 canonical receipt；不得补 async、重算旧指纹或再次 POST。gateway_busy 表示所绑定上游账号繁忙；单账号默认并发1，多个 Key/项目/客户端及 chat/媒体共享该账号执行槽；429、524、5xx 或外层超时均不触发自动创作重试，先查原任务和在途状态。
- 一项连续创作需求对应一条服务器mcv会话，由应用持久保存关联；配套工具用一份 manifest 实现。同Key可有多个项目；独立新需求使用新的项目身份，换AI聊天不自动新建Muse。接续时继续使用原关联。不同客户应使用自己的独立Key，共享Key不构成客户隔离。
- API Key只负责鉴权；mcv才是项目会话，RID是某一件作品的请求身份。不要自行指定原生Muse SID、owner、上游账号或裸ACK。
- 当前原生项目仅支持image/edit/video，bound_chat=false。不要为项目chat、工具调用、TTS、seconds/size/seed发试探请求。旧chat/附件理解走原规范，不混入项目会话头。
- 每件明确授权的新作品分配独立、稳定、同Key所有项目不重复的request-id。先保存项目操作，再提交一次。不要因为网络错误、502、超时、queued、unknown而发第二次创作。
- 每轮前读取项目状态。只在revision==confirmed_revision且没有未完成轮次时追加。冲突先核对，不自行加版本重发。
- 修改图片必须引用我选定的实际file-ID或实际本地图，并记录父资产和SHA。多张输出先确定目标，不能凭“上一张”猜。视频也明确指定要延续的图片。已有MP4不是当前生成接口的编辑参考；视频修改是明确授权的新一轮生成。
- 同一会话有助于上下文延续，但不保证人物、音色、配乐或采样一致。需要固定音轨/人物资产时明确保存参考及后期处理方案，不承诺没有验证过的连续性。

以下仅为选择 Python 工具后的语法示例，不执行；直接 HTTP 示例见调用SOP。接到明确任务后再替换实际路径和变量：
python -B muse_project.py --manifest <绝对project.json路径> create --title <项目标题>
python -B muse_project.py --manifest <同一路径> status
python -B muse_project.py --manifest <同一路径> image <明确提示词> --n 1 --request-id <本件稳定RID>
python -B muse_project.py --manifest <同一路径> edit <修改提示词> --file-id <选定真实file-ID> --n 1 --request-id <新作品RID>
python -B muse_project.py --manifest <同一路径> video <视频提示词> --reference <实际图片绝对路径> --request-id <新作品RID>
python -B muse_project.py --manifest <同一路径> resume --request-id <原RID> --wait --timeout 900

配套 Python 命令中，image无参考，有参考用edit；直接 HTTP 的引用字段按协议。脚本参考参数为--reference本地图、--file-id同Key文件、--data-image本地图路径（脚本内联编码）、--image-url公共HTTPS图片。最多4张，每张10MiB、总24MiB；不混用本地multipart和JSON类引用。必要时按原upload规范先上传，再用真实file-ID。生成后可下载较大成品，但超过参考上限的图片不能原样再引用。视频不传n。

失败与恢复必须遵守：
1. 已授权查询/执行后只接续原操作，配套工具为resume原RID。已知turn/video则GET查询，缺turn-ID则GET /v1/muse/conversations/{原mcv}/operation，带原Idempotency-Key。查询404保留needs_reconciliation，停止并给我脱敏错误，不能通过POST确认“到底有没有生成”。
2. 不删除、覆盖或迁移旧unknown canonical receipt；不换Key、机器、RID或state目录绕过保护。相同RID改prompt/参考/会话也不允许。
3. 只有我明确要求恢复原轮次时才POST原turn的/recover，配套工具对应--recover；一次恢复后GET查询，不再提交prompt、不新增Generate。底层连接可能鉴权/唤醒/注册节点，这不等于新创作，也不能宣传所有请求都是GET。缺原ACK、账号改变或仍运行时保留原任务，不猜会话、不自动再恢复。
4. 原始错误和已有输出都保留。报障包含时间及时区、端点、原RID、mcv/turn/video-ID、HTTP和固定错误码，不发送Key、Cookie、Authorization或未经脱敏的私密文件。
5. 目标能力声明relay_billing.version=2时，402读取独立billing.state：measurement_pending等待服务方核计量，payment_pending仅在我的费用授权范围内补足后查询原任务。保留原mcv、RID、turn/video和billing.request_id，不重新生成或自动充值。reserve是资金预留，不是最高消费或生成时长上限；具体金额单位和预留规则以目标声明为准，不猜币种或费率。

交付标准：
- queued/ACK、HTTP成功和文件下载只是不同阶段，不能提前声称成品完成。
- 保存实际下载路径、SHA、原RID和资产关系；复核图片/视频真实内容。容器头校验不等于完整解码、音轨或内容质量验收。
- 新增创作只做我明确要求的数量；质量修订另用新RID并明确引用原资产。保留原项目上下文及全部回执。
- 最后用中文告诉我实际完成了哪些作品、保存在何处、绑定的是哪个mcv、哪些仍未知/失败以及下一步。不要把离线测试、模型列表或旧的上游结果当作本次真实生成成功。

现在先离线检查入口和凭据配置是否存在、读取已保存项目记录，并列出发现的未解决操作。尚未收到明确的联网验证、查询或创作任务时，到此停止，不执行上面的示例；已有明确任务时，仅按该任务范围调用。
```

用于长期 AI 工作时，将项目关联记录与作品需求一起交接；使用文件工具时再携带其固定路径。不把当前聊天 ID、cwd 或最近一次 RID 当作隐式项目身份。无 HTTP/执行能力的 AI 应整理请求与缺失项，不声称已经调用。
