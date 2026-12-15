# 三亿控云 Sanyi Cloud Panel

> 一个装在你自己服务器上的中文网站管家：网页上点按钮就能建站、管数据库、传文件、跑定时任务、申请证书、看容器，不用记那些绕嘴的命令。

说实在的，这就是给咱自己服务器请的个管家。一条命令装上，打开网页就能管网站、数据库、文件、定时任务、证书这些活儿，不懂技术也能使，哪儿不会，页面上都有提示。

由 [泗水县亿晨信息科技工作室](https://www.sishuix.com) 出品 · 山东泗水 · 官网 sishuix.com

---

## 装上它（一条命令）

在服务器上（Ubuntu / Debian / CentOS / Rocky / OpenCloudOS 都行），复制这一条，粘贴回车：

```bash
curl -fsSL https://raw.githubusercontent.com/r8a6q7/sanyi-cloud-panel/main/install.sh -o /tmp/sanyi-install.sh && sudo bash /tmp/sanyi-install.sh
```

国内拉 GitHub 慢的，也可以用 Gitee 上的脚本：

```bash
curl -fsSL https://gitee.com/sanyijituan/sanyi-cloud-panel/raw/main/install.sh -o /tmp/sanyi-install.sh && sudo bash /tmp/sanyi-install.sh
```

> 已经是 root 登录的，把最后的 `sudo` 去掉就行。先下载再执行，是为了下载失败立刻停下，不会出现“命令跑完了、啥也没装上”的情况。

脚本自己把活干完：查/装 Go（版本按 `go.mod` 要的来）→ 下载源码 → 编译 → 注册成 systemd 服务并开机自启（没 systemd 的系统自动改后台常驻）→ 尝试放行 8888 端口 → 打印访问地址。

装完直接访问：**`http://你的服务器IP:8888`**（不用域名也行）

- 登录账号：`admin`
- 初始密码：安装时随机生成并打印（也可以 `cat /var/lib/sanyi-panel/initial_password.txt` 看），第一次登录逼着先改密码
- 没域名的站，输 IP 就能打开；以后买了域名，填进去就中

---

## 长啥样

| 浅色（默认） | 深色 |
| --- | --- |
| ![首页-浅色](screenshots/go-02-仪表盘.png) | ![首页-深色](screenshots/go-02b-仪表盘-深色.png) |

| 登录页 | 建站弹窗 |
| --- | --- |
| ![登录](screenshots/go-01-登录页.png) | ![建站](screenshots/go-00-建站弹窗.png) |

更多页面截图在 [`screenshots/`](screenshots/) 目录。

---

## 能干啥

- **首页**：CPU、内存、磁盘、网络一眼看明白，带历史曲线、负载和进程排行；新手三步卡片（改密码 → 建第一个站 → 加 HTTPS）做完自动打勾。
- **我的网站**：建站、改名、启停、删站，nginx 配置自动生成；没域名也能用 IP 直接打开，第二个站自动挑个空端口；绑上域名，端口自己回到 80。
- **网站文件**：上传、下载、改代码、新建删除，都锁在自己站点目录里，跑不出去。
- **数据库**：独立库、独立账号、强密码，只让本机连；能改密码、看真实大小；删库连账号一起清。
- **定时任务**：存一下就写进系统 `/etc/cron.d`，能启停、能马上跑一回。
- **网站加密锁（SSL）**：点一下真申请免费证书，快到期一键续期，状态实时显示。
- **容器（Docker）**：真列容器和镜像，启动、停止、重启；没装能一键装。
- **常用软件**：nginx、PHP、MariaDB、Redis、Docker 点一下装上；这页还能一键把 WordPress 装好，建站、建库、铺程序一条龙。
- **备份**：网站文件和数据库都能备份，回收站里的站能找回来。
- **自己更新**：面板能检查新版本、下载校验、装好；出问题自动回退，不把机器撂在半道上。
- **多人用**：能加账号，管理员和站点管理员两层身份，站点互相隔开，别的站它连名字都看不到。
- **对外接口**：能发令牌接自己的脚本，也能挂到 Claude、Cursor 这类 AI 工具上（MCP）。
- **AI 发网页**：AI 把做好的网站打个包传上来，面板先替你挑毛病，你点一下才换到线上；换坏了能退回上一版，退回本身也留底，点错了还能再点回来。

---

## 有两样先说明白

老实说，不糊弄人：

- **防火墙那页现在只管登记，不真去动系统防火墙。** 为啥？怕一不留神把你自个儿关门外头，进不来了。真要封端口，页面上会写清楚去哪儿弄。
- **角色只有两种固定身份**（管理员 / 站点管理员），没有自定义角色。这是为了不弄出“看着没权限、其实能绕过去”的口子。

---

## 装不上、出毛病咋整

| 情况 | 怎么办 |
| --- | --- |
| 国内网络拉 GitHub 慢或失败 | 从 [Releases](https://github.com/r8a6q7/sanyi-cloud-panel/releases/latest) 下源码包传上服务器，进目录执行 `bash install.sh` |
| 想自己一步步控制每一步 | 看 **[手动安装教程.md](手动安装教程.md)**，从装 Go 到 Nginx 反代、HTTPS 全有命令，能直接复制 |
| 忘了密码 | `systemctl stop sanyi-panel`，然后 `SANYI_DATA_DIR=/var/lib/sanyi-panel sanyi-panel --reset-password`，再启动服务 |
| 想知道每页到底干啥、哪些是真干活哪些只是记账 | 翻 **[使用说明书.md](使用说明书.md)**，比这份详细 |

已经下载好源码包的话，也可以指定地址装：`bash install.sh --url /路径/源码.zip`

---

## 给懂行的看

### 技术底子

- 主体用 **Go 标准库**实现（`net/http` + 自研会话 + JSON 文件落盘），全项目只有一个外部库（密码哈希用的 `golang.org/x/crypto`，BSD-3 许可），**已内置到 `vendor/`，离线可编译**。
- 编译成单个可执行文件，比 Python 版更轻更快，适合生产部署和个人自用。

### 目录结构

```
sanyi-cloud-panel-go/
├── main.go                 # 启动入口（--port）
├── config.go               # 全局配置（端口、路径、安全参数）
├── server.go               # 路由、会话中间件、模板渲染、静态资源
├── auth.go                 # 登录认证（PBKDF2 哈希 + 签名会话 Cookie）
├── store.go                # JSON 文件存储（数据访问层）
├── system.go               # 系统采集（/proc：CPU/内存/磁盘/网络/进程）
├── handlers_pages.go       # 页面处理器（各页面）
├── handlers_api.go         # API（系统/网站/数据库）
├── handlers_api2.go        # API（文件/计划任务/防火墙/SSL/Docker/应用商店/设置）
├── go.mod                  # module（纯标准库，依赖已 vendor）
├── install.sh              # 一键安装（自动下载/编译/常驻/自启）
├── web/
│   ├── templates/          # 页面模板（Go html/template）
│   └── static/             # 样式、脚本、Logo
├── data/                   # 运行时数据（store.json、演示目录）
└── LICENSE                 # 专有协议（保留所有权利）
```

### 演示模式

- **真实服务器**（以 root 运行且可写 `/www/wwwroot`）：网站、数据库、防火墙等模块直接操作真实系统。
- **开发 / 演示环境**：自动进入演示模式，数据和配置写到 `data/demo/`，方便预览和二次开发。

### 可覆盖的环境变量

| 环境变量 | 说明 | 默认值 |
| ---- | ---- | ---- |
| `SANYI_PANEL_PORT` | 端口 | 8888 |
| `SANYI_HOST` | 监听地址 | 0.0.0.0 |
| `SANYI_SECRET_KEY` | 会话签名密钥 | 自动生成并持久化到 data/secret_key |
| `SANYI_NGINX_WEB_ROOT` | 站点根目录 | /www/wwwroot |
| `SANYI_DEMO` | 强制演示模式 | 自动判定 |

### 安全上做了哪些

- 密码 PBKDF2 加盐哈希存储
- 登录失败多次临时锁定（5 次 / 300 秒），锁定依据不采信客户端能伪造的请求头
- 会话 Cookie HMAC-SHA256 签名、12 小时有效、HttpOnly + SameSite；改密后旧会话立刻失效
- 会话密钥每台机器单独生成、落盘 0600；源码里不留默认密钥，生成不出来宁可停机
- 文件管理所有读写都经过受限句柄，路径逃出站点根在内核层就被拒，不是“先检查再打开”
- 上传先写临时文件再改名，写到一半失败不会毁掉原文件
- 所有写操作记操作日志，可审计
- 未登录的 API 统一返回 401，前端自动跳登录

自检和持续保证：

| 文件 | 干什么 |
|---|---|
| [`SECURITY.md`](SECURITY.md) | 加功能前照着过一遍的自检清单（每条写了怎么验） |
| [`docs/威胁建模.md`](docs/威胁建模.md) | 一页纸模板：动手前先写清“谁能进来、能碰到什么” |
| [`.github/workflows/security.yml`](.github/workflows/security.yml) | 每次 push 自动跑 govulncheck + gosec + `go test -race`，红了合不进去 |

本地自己跑一遍：

```bash
gosec -exclude-dir=vendor -exclude=G104,G301,G306,G302,G115 ./...
govulncheck ./...
go test -race ./...
```

### 手动编译（开发调试用）

```bash
go build -o sanyi-panel .     # 编译（依赖已 vendor 内置，不用联网）
./sanyi-panel --port 8888     # 启动，访问 http://服务器IP:8888
```

## 📄 License

专有协议，**保留所有权利**。面板可部署到你自己的服务器管理自有业务；未经版权方书面授权，不得复制、修改、再分发、转售或用于商业经营。

Copyright (c) 2026 泗水县亿晨信息科技工作室
官网：https://www.sishuix.com

---

## 📮 找我们：微信 & 抖音

<p align="center">
  <b>公众号「三亿财团」，抖音「王强.中国」</b><br>
  <sub>面板更新了啥、装机踩了啥坑、服务器咋能省俩钱，两边都唠；有想法直接留言，我看见了就回。</sub>
</p>

<table align="center">
  <tr>
    <td align="center" width="160"><img src="screenshots/微信二维码.png" width="150" alt="三亿财团 微信公众号二维码"><br><sub>微信 · 三亿财团</sub></td>
    <td width="40"></td>
    <td align="center" width="160"><img src="screenshots/抖音二维码.png" width="150" alt="王强.中国 抖音二维码"><br><sub>抖音 · 王强.中国</sub></td>
  </tr>
</table>

---

## 🏢 关于出品方

三亿控云由 **泗水县亿晨信息科技工作室** 开发和维护。

“三亿”是仨孩子的意思——在我这儿，他们就是最大的家底。这面板是给他们攒的，也是给咱这些自己动手鼓捣服务器的人攒的。

我们在山东泗水，做本地的官网建设、微信小程序、业务系统和网站运维。不套模板，源码交付归你，本地可上门，一般 7–15 天上线。

- 官网：<https://www.sishuix.com>
- 邮箱：sishuix@foxmail.com

这个面板是我们自己天天在用的工具，用顺手了就公开出来。有建站、小程序、系统开发或者服务器运维的需求，欢迎来聊。

---

**三亿控云 · Sanyi Cloud Panel（Go 版）** — 让每一台云服务器触手可及。
