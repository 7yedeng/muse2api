# 候选验证记录

日期：2026-11-18。此记录区分源码／合成测试与真实上游验收。

## 已执行

| 范围 | 结果 | 实际覆盖 |
| --- | --- | --- |
| Go adapter | 19 个回归通过，`go vet` 通过 | fake backend 覆盖双 listener、管理 Origin、一次性码、AES-GCM／重启、Cookie 旋转、鉴权、SSE、幂等、unknown、worker 与下载资源边界；另含 2 个真实 TCP 延迟／缺失请求体检查 |
| 本机脚本与发布门禁 | 14 个 Python 检查通过 | 私密配置不覆盖、literal env、实际二进制空状态启动、真实 loopback 请求、文档链接、发布扫描绕过回归 |
| 便携客户端 | 23 个合成检查通过 | 502 保留原 ID、只读恢复、回执提交证据、完整下载、不覆盖、代理／重定向、输入上限与不重发 |
| 浏览器扩展 | 4 个 Node 检查及 popup 内存 mock 场景通过 | 精确 Muse origin、拒绝隐私窗口、三 Cookie 名、loopback 目标、输入过滤；没有读取真实浏览器数据 |
| Skill | 两份元数据校验通过，独立 forward-test 通过 | 合成视频创建一次再 GET 下载，旧 502 图片仅 GET 恢复；原提交证据不会被后续 completed 覆盖 |
| 构建 | Windows 实际进程 smoke 与 Linux amd64 交叉编译通过 | 启动和编译能力，不代表真实账号或 Linux 运行验收 |

源码候选按明确白名单组装，检查 Git 实际暂存的 blob，而不是只查工作目录。发布门禁拒绝真实环境、运行目录、会话／设备身份、日志、媒体、二进制、软链接或 junction，并检查常见密钥格式、个人路径与非示例账号信息。发布前还要核对最终 commit 和源码 ZIP；扫描通过不能取代人工内容及许可复核。

## 尚未执行

- 在真实 Chrome／Edge 安装扩展、授权真实 Muse 账号及浏览器 CORS 验收。
- 用本候选完成真实上游文字、图片、视频和重启后推理。
- Docker 镜像构建、Compose 运行及真实 Caddy／TLS 部署。
- 真实 Sub2API / New API 文字与媒体链路，以及多个调用者的资源隔离。

以上未验收项不能由 mock、模型列表、ready 或加密文件存在来替代。需要真实验收时，使用使用者自己的私密配置与账号，显式授权一次作品创建并保留原 request-id。CI 不配置上游账号，也不创建真实媒体。

## 复现离线检查

```sh
go test ./... -count=1
go vet ./...
python -B -m unittest discover -s tests -v
python -B -m unittest discover -s skills/muse2api-client/scripts -p test_muse_client.py -v
node --test browser-extension/auth.test.mjs
python -B scripts/audit_release.py
```

最后一项读取当前 Git index；空 index 不会得到通过结果。审计输出只含文件、行号和规则类别，不打印被匹配的凭据。私密附加规则与审核清单应写在源码仓库之外；不要把运行回执或机器私密扫描规则加入 Git。

## 2026-11-28 高级项目模式

独立advanced模块保留原App，固定认证workspace/SID/前ACK，提供项目、轮次、原RID查询恢复和文件接口。SDK从原固定模块加本项目25份实质文件patch准备；29份仅CRLF差异未加入。只在测试夹具中将长伪Cookie改短，不改上游协议行为；真实凭据没有进入源码。SDK的MIT/第三方声明和Unlicense/BSD文本保留，不宣称历史许可缺口已解决。

公开模块自己的离线验证已执行：固定SDK完整测试与vet、原App完整Go测试与vet、高级网关完整Go测试与vet；根Python 24项、项目客户端58项、旧客户端23项、扩展Node 4项通过。新增覆盖单用户owner伪造拒绝、AES快照及显式旧密文只读转换、origin规范化/隔离、跨项目素材、原RID恢复和旧服务器拒绝。

Go假上游与Python通过真实本机HTTP联调：两份项目分配不同SID，同项目image→edit→video保持同SID和准确素材父子关系；重开manifest、旧轮次恢复及同RID重复调用不增加fake模型次数，合计4次合成创作、0次真实上游请求。Windows高级二进制构建通过，Skill元数据与文档链接检查通过。精确commit的Linux检查由本次PR的check和advanced两项CI复核；这些不是你的账号或任意云端部署的真实生成验收。

发行审计读取确切Git index。网络策略CIDR、注入式网络测试URL及SDK diff中原有伪Cookie/动态token表达式触发的少数静态误报，单列在scripts/audit-public-lines.json，以文件/规则/整行SHA固定逐条复核；改一个字后不再豁免。不得借此放过provider-token、JWT、private-key或用户环境数据。

## 2026-12-01 异步图片客户端本地验证

新增14项离线协议回归，覆盖JSON/multipart async字段、严格202任务句柄、只GET原turn至真实图片data、缺图停止、原RID升级不重发及旧回执/指纹字节保持。真实loopback HTTP在假生成器阻塞时快速返回202，释放后GET完成，全程唯一一次图片POST。通用客户端另保留MUSE_BASE_URL规范化与origin隔离测试；个人named-Key入口不包含在公开包中。

这些是本机候选/客户端验证，不代表生产部署、真实Muse生成或你自己的Key已通过。实际运行时先查async_images能力；缺少时保持旧同步模式。项目客户端检查命令：`python -B -m unittest discover -s skills/muse2api-project/scripts/tests -v`。

## 2026-12-01 媒体输出意图与原生失败日志本地验证

高级网关在新媒体派发时补充输出类型、图片数量和真实文件要求，图片明确要求单张静态图，含参考时明确编辑或变换，视频明确要求视频。原始提示词、参考字节与 MIME、输入指纹及原生选项保留；聊天、旧 RID、旧 unknown 和原 ACK 恢复不重发。原生轮次新增固定字段失败日志，覆盖 SDK 错误、缺少匹配媒体、文件登记失败和缺少 ACK，测试确认日志不包含合成的原生 SID、ACK、owner、提示词、私密地址或原始错误文本。

本次先在 `GOPROXY=off`、`GOSUMDB=off` 下执行 `python -B scripts/prepare_advanced_sdk.py`，固定 SDK 完整树与补丁校验通过，SDK 补丁和清单未改。在同样离线配置下，高级网关 `go test -p 1 ./... -count=1 -timeout=180s` 与 `go vet -p 1 ./...` 通过；原有同步/异步指纹固定夹具保持不变。另执行 Python `test_documentation.py` 2 项、`test_advanced_release.py` 3 项、`test_sdk_tree.py` 3 项，共 8 项通过。

媒体派发和恢复测试使用内存 HTTP 记录器、本地临时存储与 fake SDK，没有配置真实上游账号、调用真实创作接口或生成作品。这些结果只验证公开源码的本地行为，不代表已部署，也不代表真实上游已按新提示词生成静态图片；提示词约束仍须由之后获授权的实际产物验收确认。unknown 仍保留原身份和围栏，只查询或显式恢复原操作。
