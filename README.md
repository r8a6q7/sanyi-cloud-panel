<p align="center">
  <img src="web/static/img/logo.svg" width="82" alt="三亿控云">
</p>

<h1 align="center">三亿控云</h1>

<p align="center">
  装在你自己服务器上的中文网站管家 —— 点按钮建站，不用背命令
</p>

<p align="center">
  <a href="https://github.com/r8a6q7/sanyi-cloud-panel/releases/latest"><img src="https://img.shields.io/github/v/tag/r8a6q7/sanyi-cloud-panel?label=version&color=2dd4bf" alt="version"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-AGPLv3-3b82f6.svg" alt="license"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27-00ADD8.svg" alt="go"></a>
  <img src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-444.svg" alt="platform">
  <img src="https://img.shields.io/badge/依赖-2%20个%20已内置-2dd4bf.svg" alt="deps">
</p>

<p align="center">
  <sub>由 <a href="https://www.sishuix.com">泗水县亿晨信息科技工作室</a> 出品 · 山东泗水 · 免费</sub>
</p>

<p align="center">
  <sub>Self-hosted panel for your own Linux server — install with one command, then manage sites, databases, backups and apps from the browser. Documentation is in Chinese.</sub>
</p>

---

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="internal/panel/assets/screenshots/readme-01b-首页-深色.png">
    <img src="internal/panel/assets/screenshots/readme-01-首页.png" width="1180" alt="面板首页">
  </picture>
</p>

<p align="center">
  <sub>首页：CPU、内存、磁盘、网络一眼看明白，新手三步做完自动打勾</sub>
</p>

---

## 这是啥

给咱自己服务器请的一个管家。一条命令装上，打开网页就能管网站、数据库、文件、定时任务、证书这些活儿。

不懂技术也能使，哪儿不会，页面上都写着。

**装它不需要你先学会什么。** 不用会敲命令、不用会配 nginx、不用知道什么叫「反向代理」。

---

## 建个站，半分钟

点右上角「新建网站」，起个名字，点一下，就完了。

目录、端口、nginx 配置它自己生成。80 端口被占了，它自己挑一个能用的，还会告诉你云厂商那边该放哪个端口。

不用改配置文件，不用重载服务，不用登服务器。

---

## 装上它

接一条命令，粘贴，回车：

```bash
curl -fsSL https://raw.githubusercontent.com/r8a6q7/sanyi-cloud-panel/main/install.sh \
  -o /tmp/sanyi-install.sh && sudo bash /tmp/sanyi-install.sh
```

国内拉 GitHub 慢的，用 Gitee 这条：

```bash
curl -fsSL https://gitee.com/sanyijituan/sanyi-cloud-panel/raw/main/install.sh \
  -o /tmp/sanyi-install.sh && sudo bash /tmp/sanyi-install.sh
```

跑起来先打出四句话（怎么给的、数据在谁那儿、误操作谁担、备案谁负责），看完输 `agree` 回车才开始装；脚本/自动化里跑就加 `--agree`。

装完直接开 **`http://你的服务器IP:8888`**

- 账号 `admin`，初始密码安装时会打出来（也能 `cat /var/lib/sanyi-panel/initial_password.txt` 看）
- 第一次登录会逼你先改密码，不改别的页面进不去

<details>
<summary><b>这条脚本到底干了什么（点开看）</b></summary>

按顺序做五件事，每步失败都会停下告诉你哪步错了：

1. 看系统是不是它认识的（Ubuntu / Debian / CentOS / Rocky / OpenCloudOS）
2. 查有没有 Go，没有就装（版本按 `go.mod` 要的来）
3. 下载源码、编译成一个可执行文件
4. 注册成系统服务，开机自己起来（没有 systemd 的系统改成后台常驻）
5. 尝试放行 8888 端口，最后把访问地址打给你

**为什么先下载再执行？** 直接 `curl | bash` 的话，网络一断，脚本跑到一半停了，你以为装完了其实啥也没装。先下载能让它当场失败。

**想自己一步步来？** 看 [手动安装教程.md](手动安装教程.md)，从装 Go 到 Nginx 反代、HTTPS 全有命令，能直接复制。

</details>

---

## 升级到新版本

面板里点两下就能升：设置页「更新和维护」→「查一下有没有新版」→ 点「升级到 vX」；有新版本时顶栏也会亮一个「升到 vX」。它会自己下载、核对校验值、换文件、重启，一分钟左右，新版本起不来会自动退回你现在这版，不会把面板弄坏。

**跑的是 2.0.4 或更早的版本，可能压根看不到那个按钮。** 这是老版本页面自己的毛病，2.0.5 已经修好；但老版本靠界面升不上来，得在服务器上执行一次下面这三条（`你的面板密码` 换成真的，管理员用户名不是 `admin` 的也改一下）：

```sh
curl -s -c /tmp/ck --data-urlencode "username=admin" --data-urlencode "password=你的面板密码" http://127.0.0.1:8888/login -o /dev/null -w "登录 %{http_code}\n"
curl -s -b /tmp/ck -X POST -H "X-Sanyi-Confirm: 1" http://127.0.0.1:8888/api/update/apply
sleep 90; curl -s http://127.0.0.1:8888/healthz
```

第一条回 `登录 302` 是登进去了；第二条回 `{"code":0, ..., "from":"2.0.3", "to":"2.0.5"}` 是开始装了；等一分多钟第三条回 `ok 2.0.5`，就升好了，浏览器刷新一下就是新版。

几个提醒：端口不是 8888 的（装的时候用 `-port` 改过）把地址一起改掉；升级那几十秒面板打不开是正常的，别重复点；老版本升完会在面板目录留一个 `web.old`，几百 KB，删了没事；用完 `rm -f /tmp/ck` 把登录凭据清掉。

---

## 长啥样

<table>
  <tr>
    <td width="50%"><img src="internal/panel/assets/screenshots/readme-02-我的网站.png" width="100%"><br><sub><b>我的网站</b>：建站、启停、删站，服务器配置自动生成</sub></td>
    <td width="50%"><img src="internal/panel/assets/screenshots/readme-03-数据库.png" width="100%"><br><sub><b>数据库</b>：独立库独立账号，只让本机连，删了能捞回来</sub></td>
  </tr>
  <tr>
    <td width="50%"><img src="internal/panel/assets/screenshots/readme-04-网站文件.png" width="100%"><br><sub><b>网站文件</b>：像用文件夹一样，锁在自己站里出不去</sub></td>
    <td width="50%"><img src="internal/panel/assets/screenshots/readme-05-常用软件.png" width="100%"><br><sub><b>常用软件</b>：nginx、数据库、PHP、Redis，一键装好；PHP 的上传大小、内存、进程数也能在面板里调</sub></td>
  </tr>
  <tr>
    <td width="50%"><img src="internal/panel/assets/screenshots/readme-06-备份与诊断.png" width="100%"><br><sub><b>备份与诊断</b>：出事有备份能退，说不清就打个诊断包</sub></td>
    <td width="50%"><img src="internal/panel/assets/screenshots/readme-01-首页.png" width="100%"><br><sub><b>首页</b>：开机就告诉你哪儿不对，新手三步自动打勾</sub></td>
  </tr>
</table>

更多截图在 [截图目录](internal/panel/assets/screenshots/) 里，浅色深色都有。

---

## 能干啥

<table>
  <tr>
    <td width="50%" valign="top">
      <b>首页</b><br>
      CPU、内存、磁盘、网络带历史曲线，还有负载和吃内存最多的进程。
    </td>
    <td width="50%" valign="top">
      <b>我的网站</b><br>
      没域名也能用 IP 直接打开；第二个站自动挑空端口；绑上域名端口自己回到 80。
    </td>
  </tr>
  <tr>
    <td valign="top">
      <b>网站文件</b><br>
      上传、下载、改代码、新建删除，全部锁在自己站点目录里，跑不出去。传多大按这台机器的月流量分档，视频不收、超了当场拒。
    </td>
    <td valign="top">
      <b>数据库</b><br>
      建库自动配独立账号强密码，只让本机连；删库前先自动留一份。
    </td>
  </tr>
  <tr>
    <td valign="top">
      <b>客户与公告</b><br>
      给客户开只读账号，只看自己的站；到期自动挂“已到期”提示页，不删文件；续费登记当场恢复；发一条公告，客户后台顶上就有横幅，到点自动出现消失。
    </td>
    <td valign="top">
      <b>开工前四句话</b><br>
      安装、首次登录各看一次，就四句白话，不塞小字。看明白点同意才进得去。
    </td>
  </tr>
  <tr>
    <td valign="top">
      <b>网站日志 · 流量账</b><br>
      每个站单独记访问和错误日志，按关键字筛，不用再登服务器 tail。设置页能看这个月一共跑了多少 G、占月流量百分之几、月底大概多少。
    </td>
    <td valign="top">
      <b>定时任务</b><br>
      存一下就写进系统的 cron，能启停、能马上跑一回看效果。
    </td>
  </tr>
  <tr>
    <td valign="top">
      <b>免费证书</b><br>
      点一下真去申请，快到期一键续，状态实时显示。
    </td>
    <td valign="top">
      <b>备份与还原</b><br>
      网站文件和数据库都能备；回收站里的站和库都找得回来。
    </td>
  </tr>
  <tr>
    <td valign="top">
      <b>一键装 WordPress</b><br>
      建站、建库、铺程序、填好账号密码，一条龙。
    </td>
    <td valign="top">
      <b>从其他面板搬过来</b><br>
      认得你机器上原有的站和库，接进台账，不删不改。
    </td>
  </tr>
  <tr>
    <td valign="top">
      <b>PHP 参数</b><br>
      传大图失败、一忙就 502？改上传大小、内存和进程数，改完就生效，不用登服务器改配置文件。
    </td>
    <td valign="top">
      <b>给 AI 用</b><br>
      能挂到 Claude、Cursor 这类工具上，让 AI 帮你查服务器、发网页。
    </td>
  </tr>
  <tr>
    <td valign="top">
      <b>应用托管</b><br>
      自己写的程序（Go、Node、Python 都行）挂到域名上：启停、崩了 3 秒拉起来、机器重启自己回来，日志点开就看。后端端口留空它自己挑个空的。<br>
      现成的镜像（nginx、redis、你自己打包的）也能直接跑：一个应用一个容器，填镜像和容器里的端口就行，卷、环境变量、内存上限可选。
    </td>
    <td valign="top">
      <b>能不能交付</b><br>
      点一下挨个查：重启回来吗、半夜崩了有人拉吗、出事有日志吗、是独立账号吗、内存有顶吗、只听本机吗、域名进得来吗。差哪项、怎么补，直接说。
    </td>
  </tr>
  <tr>
    <td valign="top" colspan="2">
      <b>自己更新</b><br>
      检查新版本、下载、核对校验值、装好；装不上自动退回你原来那版。
    </td>
  </tr>
</table>

---

## 它不做什么

老实说，不糊弄人。下面这些做不到，或者故意不做：

- **不假装能装任意环境。** 只认 Ubuntu / Debian / CentOS / Rocky / OpenCloudOS 这几家，别的系统上跑不起来就是跑不起来。
- **防火墙能真下发，但故意管得死。** 认 firewalld、ufw、iptables 三套，每条规则都能撤回。唯独拒绝类规则只要可能盖住 SSH 或面板端口，它直接不执行、先说清为什么——怕一条命令把人锁在门外，只能去云控制台救。
- **身份只有两种**：管理员、站点管理员。没有自定义角色——为了不弄出「看着没权限、其实能绕过」的口子。
- **多用户还在做。** 现在加账号能用，但把文件、备份、定时任务这些放给站长，得先把权限边界收到单站，这一步还没做完。**自己一个人用最省心。**
- **不替你写网站内容。** 它管的是服务器那摊事，你的网站长什么样得你自己来。

---

## 常见问题

<details>
<summary><b>忘了密码怎么办</b></summary>

三步，跑完屏幕上会打出一串临时密码，用它登进去、第一件事改掉：

```bash
systemctl stop sanyi-panel
SANYI_DATA_DIR=/var/lib/sanyi-panel sanyi-panel --reset-password
systemctl start sanyi-panel
```

临时密码同时写进 `/var/lib/sanyi-panel/initial_password.txt`，改完密码这个文件自动删。

</details>

<details>
<summary><b>8888 打不开</b></summary>

三个地方按顺序看：面板起没起来（`systemctl status sanyi-panel`）、本机能不能通（`curl -I http://127.0.0.1:8888`）、云厂商的安全组放没放 8888。安全组最常见——控制台里加一条入站规则，允许 8888。

</details>

<details>
<summary><b>能和别的面板一起装吗</b></summary>

能装，但别同时管同一批站。两套东西各写一遍 nginx 配置，最后谁覆盖谁说不清。建议先把对方的站搬过来（面板里有「从其他面板搬过来」这一页），确认没问题再停掉它。

</details>

<details>
<summary><b>会不会把我服务器搞乱</b></summary>

它只碰这几样：`/www/wwwroot` 下的站点、`/etc/nginx/conf.d/sanyi-*.conf`、`/etc/cron.d` 里自己写的那几条、自己的数据目录 `/var/lib/sanyi-panel`。别的地方不动。所有写操作都记操作日志，出事了能查是谁什么时候干的。

</details>

<details>
<summary><b>国内拉 GitHub 慢、装不上</b></summary>

从 [Releases](https://github.com/r8a6q7/sanyi-cloud-panel/releases/latest) 下源码包传上去，进目录 `bash install.sh`。也可以指定本地包：`bash install.sh --url /路径/源码.zip`。

</details>

<details>
<summary><b>程序挂上去了，打开是 502</b></summary>

按这个顺序看：程序自己起没起（应用那一行点「看日志」最快）、它听的地址是不是 `127.0.0.1:端口`、端口跟面板里填的是不是同一个。程序只挂了某个路径（比如 `/api`）的话，打开根路径本来就没内容，换成那个路径再试。
</details>

<details>
<summary><b>面板管着的程序，重启机器后没回来</b></summary>

点应用那行的「能不能交付」，它会把差哪项直接说出来。最常见两种：服务文件里没写开机自启（「改」一下保存就重装好了），或者程序自己一启动就崩（「看日志」里有原因）。
</details>

---

## 给懂行的看

<details>
<summary><b>技术底子、目录结构、环境变量、安全设计</b></summary>

### 技术底子

- 主体用 **Go 标准库**（`net/http` + 自研会话 + JSON 落盘）。第三方依赖只有两个：MySQL 驱动 `go-sql-driver/mysql`、密码哈希 `golang.org/x/crypto`，**都已 vendor 进仓库，离线可编译**。
- 编译成单个可执行文件，扔上去就能跑，不用装运行时。

### 目录结构

```
sanyi-cloud-panel-go/
├── main.go                  # 入口，只负责把服务起起来
├── internal/panel/          # 功能代码全在这：路由、站点、数据库、备份、应用托管、证书…
│                            #   按话题分文件，一个话题一个文件，不是一类东西一个文件
├── cmd/sanyi-license/       # 许可证签发小工具
├── web/templates/           # 页面模板，运行时从磁盘读——改了不用重新编译，重启即可
├── web/static/              # 样式、脚本、Logo
├── internal/panel/assets/   # 使用说明书、截图
├── docs/                    # 给 AI / 程序看的接口约定
├── scripts/                 # 文档与路径闸门、发版脚本
├── install.sh               # 一键安装
└── LICENSE
```

### 环境变量

| 变量 | 说明 | 默认 |
| --- | --- | --- |
| `SANYI_PANEL_PORT` | 端口 | 8888 |
| `SANYI_HOST` | 监听地址 | 0.0.0.0 |
| `SANYI_DATA_DIR` | 数据目录（台账、日志、备份） | 程序目录下的 `data` |
| `SANYI_SECRET_KEY` | 会话签名密钥 | 自动生成并落盘 |
| `SANYI_NGINX_WEB_ROOT` | 站点根目录；站点日志放在它旁边的 `wwwlogs` | /www/wwwroot |
| `SANYI_DEMO` | 强制演示模式（正常是自动判定：站点根写不进去就当演示） | 自动判定 |

### 安全上做了哪些

- 密码 PBKDF2 加盐哈希；登录失败 5 次锁 300 秒，锁定依据不采信客户端能伪造的请求头
- 会话 Cookie HMAC-SHA256 签名、12 小时有效、HttpOnly + SameSite；改密后旧会话立刻失效
- 站点路径换算完再验一遍是不是还落在站点根里，软链接也解析过，用 `../` 或软链跳不出去
- 上传先写临时文件再改名，写到一半失败不会毁原文件
- 所有写操作记操作日志

持续保证：每次推送自动跑 `go vet`、`go test -race`、`govulncheck`、`gosec`，结果都在 Actions 里，红了得回来修。清单在 [`SECURITY.md`](SECURITY.md)。

### 自己编

```bash
go build -o sanyi-panel .     # 依赖已 vendor，不用联网
./sanyi-panel --port 8888
```

### 仓库怎么分工

- 这个公开仓是**发布镜像**：只放发出去的内容，版本号就是 tag，下载在 Releases。
- 开发在私有仓里进行，那边才有流水线配置和测试环境；每次发版由脚本把对外内容同步过来，两边的文件除了流水线配置其余一致。
- 想要能跑 CI 的完整开发布局，按上面「自己编」加一份自己的 `.cnb.yml` 或 GitHub Actions 即可，本仓有意不带流水线配置，免得把测试环境的地址混进来。

</details>

---

## 文档都在这儿

- **装**：[手动安装教程.md](手动安装教程.md) —— 不用一键脚本，从装 Go 到 Nginx 反代、HTTPS，每条命令都能直接复制
- **调接口**：[对外API说明.md](对外API说明.md) —— 每个接口吃啥、吐啥、错误码什么意思
- **让 AI 接进来**：[docs/AI部署接口约定-v1.md](docs/AI部署接口约定-v1.md) —— 给 Claude、Cursor 这类工具看的约定，照着配就能让 AI 干活
- **改了什么**：[CHANGELOG.md](CHANGELOG.md) —— 一版一版记
- **安全上做了什么**：[SECURITY.md](SECURITY.md) —— 做了哪些、没做哪些、漏洞往哪报
- **装完怎么用**：登录后点右上角「帮助」，说明书跟着面板走，跟你装的这版对得上

---

## 许可证

**AGPLv3**。就三句：

- 自己用、给客户装、拿它帮人运维收费，都可以，不要钱。
- 改了它，又发给别人、或者放到网上让人用（给客户开个面板账号也算），就得把你改的那份也按 AGPLv3 公开，并且留着原作者的署名和协议声明。
- 不想公开改动、想贴自己的牌子对外卖（白标）、想闭门做成自己的商业产品，那就买商业授权。

**白标要单独买。** 面板里有个「白标」开关，打开之后能把面板名、公司名、logo、页脚、官网地址全换成你自己的，界面上不再出现"三亿"字样。这个开关默认是关的，得拿一串授权码才打得开——不是界面上藏个按钮，是没码直接拒绝。授权码一次一码、不绑机器，换服务器照样能用。免费版去不掉"三亿"字样，这点先说清楚。

英文全文在 [`LICENSE`](LICENSE)，中文白话说明在 [`LICENSE.zh.md`](LICENSE.zh.md)，两边不一致时以英文原文为准。

商业授权、白标、二次开发：邮箱 597396128@qq.com，或公众号「三亿财团」留言。

Copyright (c) 2026 泗水县亿晨信息科技工作室

---

## 找我们

<p align="center">
  <b>公众号「三亿财团」 · 抖音「王强.中国」</b><br>
  <sub>面板更新了啥、装机踩了啥坑、服务器咋能省俩钱，两边都唠；有想法直接留言，看见了就回。</sub>
</p>

<table align="center">
  <tr>
    <td align="center" width="160"><img src="internal/panel/assets/screenshots/微信二维码.png" width="150" alt="公众号二维码"><br><sub>微信 · 三亿财团</sub></td>
    <td width="40"></td>
    <td align="center" width="160"><img src="internal/panel/assets/screenshots/抖音二维码.png" width="150" alt="抖音二维码"><br><sub>抖音 · 王强.中国</sub></td>
  </tr>
</table>

<p align="center">
  <sub>三亿是仨孩子的意思 —— 在我这儿，他们就是最大的家底。</sub><br>
  <sub>这面板是给他们攒的，也是给咱这些自己动手鼓捣服务器的人攒的。</sub>
</p>

<p align="center">
  官网 <a href="https://www.sishuix.com">sishuix.com</a> · 邮箱 sishuix@foxmail.com<br>
  <sub>山东泗水 · 本地可上门 · 官网、小程序、业务系统</sub>
</p>
