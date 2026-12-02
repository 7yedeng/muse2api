# 原生创作项目模式：安装与登录

这是独立、可运行的 opt-in 网关。原 `scripts/run.py` 与浏览器扩展流程保持；高级模式由 `advanced/gateway` 和经过校验的 SDK patch 构建，默认不能与旧服务同时占用18688；高级模式可用独立的 MUSE2API_ADVANCED_LISTEN 选择其他数字 loopback 端口。两个模式的会话密文、媒体任务和文件合同独立。

需要 Go（以高级模块go.mod为准）、Python3.10+、Git。初始化一次私密配置：

```sh
python scripts/init_config.py
python scripts/run_advanced.py --build-only
```

构建会从Go校验过的固定SDK模块下载源码到被Git忽略的`runtime/advanced-sdk`，核对完整原文件清单SHA，应用`advanced/sdk.patch`并复核完整输出树SHA。重新构建也检查全部源码、go.mod/go.sum与许可文件，拒绝额外文件和改动，不只校验25份patch文件。不会读取账号、Cookie或调用模型。首次构建需要能访问Go模块；不能跳过校验，也不要把生成目录提交到仓库。校验失败时保留现场，先人工核对并将原生成目录移至自己的备份位置，再重新准备；不自动清理或覆盖未知内容。

在本机私密`.env`增加自己的`MUSE2API_EMAIL`。API Key和32字节会话加密Key由初始化工具生成，不能写进聊天、公共代码或示例。保留旧文件，初始化不会覆盖。

```sh
python scripts/run_advanced.py
```

然后打开`http://127.0.0.1:18688/setup`，填写自己的邮箱；不填密码时使用邮箱验证码。验证码只填在本机页面。上游条款、地区、账号准入仍需本人完成；验证码登录不是所有账户均成功的保证。页面ready/saved与上游推理成功分开判断，不生成图片/视频探活。

## 已在网页登录：复用自己的显式扩展授权

当验证码路径不可用时，沿用原浏览器扩展完成授权：

1. 启动兼容模式`python scripts/run.py`，按原五步流程从自己的Muse网页显式授权扩展，确认管理页ready/persisted。
2. 核对原任务，等待正在运行的调用结束，然后停止这个本机服务。保留全部旧回执和媒体；unknown不代表未生成。
3. `.env`中填写自己的`MUSE2API_EMAIL`，执行下面命令一次：

```sh
python scripts/run_advanced.py --import-legacy
```

高级网关仅在内存中读取这个实例已有的AES-GCM会话密文，转换为新会话快照并重新GET官网session验证；不扫描浏览器Profile、不打印Cookie、不覆盖原密文。高级模式将验证后的会话另行加密保存。之后重启使用不带`--import-legacy`的普通命令，避免反复导入旧Cookie。

这只迁移本人必要登录会话。**不迁移旧任务或回执，不把旧unknown改用高级模式补发，不复制旧媒体ID。**旧作品仍由原模式、原账本与原ID查询下载。独立的新创作才建立新项目。

## 运行目录与权限

配置根`MUSE2API_DATA_DIR`默认`runtime`。高级服务工作目录为其下`advanced`，持久数据在该目录`data`；新会话位于`data/private/session.enc`，独立owner标识和所有文件/轮次状态也要一起保留。保留会话加密Key，Key丢失无法解密会话。Windows设置当前用户和SYSTEM的私密目录ACL，Unix使用0700/0600。

默认单用户owner由本机私密标识生成并持久化；用户不能通过请求头选择owner。一个实例一枚API Key，多客户端共享这个Key的权限。新项目分别分配mcv/SID；mcv不是独立授权凭据。

只有自建受信中转边缘需要`MUSE2API_TRUST_RELAY_OWNER=true`。此时内部网关Key不能交给公网客户；边缘必须认证客户并自己生成owner，清除客户伪造头。默认false，直接调用不需要或允许X-Muse-Owner。

## 自有域名、服务器与回退

网关默认监听`127.0.0.1:18688`，可在私密配置中用`MUSE2API_ADVANCED_LISTEN`设置其他数字 loopback IP 和显式端口（直接运行二进制对应`MUSE_LISTEN_ADDRESS`）；不允许非 loopback 监听。管理与业务仍在该实例同一端口。公开TLS反代只允许`/v1/`业务路径，拒绝`/setup`、`/health`和其它路径；Host 必须与该实例配置的 loopback 地址及端口相符，不能用原始公网 Host。示例见[反代配置](../deploy/advanced-nginx.conf)。它面向Python等程序客户端，不自动开放浏览器跨域调用；浏览器前端需要另做明确的Origin/CORS白名单，不能对管理入口解除来源检查。服务器管理走同端口SSH-L，不能公开管理页。

停机前核对所有在途请求，包括同步chat，不只看异步video。单个数据目录只能一个writer。重新登录须保留工作区与SID/ACK绑定；fresh工作区或实际执行lease改变时拒绝，不将VMID当作官方AccountID。

回退时只切回原服务及原独立数据目录；不复制旧数据覆盖新作品，不清回执，不将新任务改用旧模式重做。旧服务没有capabilities端点，项目调用器会停止原生模式。账户过期、工作区迁移和原ACK不可用需要有证据的恢复，不能手改摘要解锁。

接下来按[项目调用SOP](advanced-calling.md)使用自己的端点和Key。协议与全部新增端点见[高级协议](advanced-protocol.md)。

高级模式默认loopback18688及12分钟操作上下文；新增高级专用监听配置不复用兼容模式的 MUSE2API_LISTEN、ADMIN_LISTEN、GENERATE_TIMEOUT。参考图片/下载及SDK等待仍按协议各自限制；不要把生成时长软提示当超时或秒数硬参数。


多个独立账号的部署和原项目固定路由见 [账号池接线](../advanced/router/README.md)。每份 Gateway 用自己的配置与数据目录、会话加密 Key 和端口；不得把同一个数据目录交给多个进程，也不得复制一份会话冒充独立账号容量。
