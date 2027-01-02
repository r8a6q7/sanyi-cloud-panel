# 三亿控云 · 对外 API 说明

给人看的，也是给你那个 AI 助手看的。照着填就能用。

---

## 一、这玩意儿是干啥的

让别的程序（监控、脚本、AI 助手）能查你的面板，不用把登录密码交出去。

**一句话记住边界**：它能看，能干几件有限的小事；要改要紧的东西，得有人在面板上点一下。

| 能不能 | 具体 |
| --- | --- |
| ✅ 能查 | 网站列表、数据库列表、磁盘和负载、日志、证书到期、系统概况、网站通不通、目录里有什么 |
| ✅ 能做的小事 | 建一份备份、申请证书、续期证书、生成诊断包 |
| ✅ 能发网页 | 把一个站整站换成新版本，**提交后要有人在面板点确认**（见第九节，站点开了自动发布才不用点） |
| ❌ 做不了 | 删站、删库、装软件、改防火墙、改用户、改设置、改定时任务 |

做不了的那些，必须人在面板上亲手点。原因不复杂：人删错会犹豫，AI 删错不会，还会用很客气的语气回一句"已完成"。

---

## 二、怎么拿到令牌

1. 面板 → 设置 → **对外 API（给别的 AI 或程序用）**
2. 点「生成一串令牌」
3. 填这几样：
   - **名字**：给谁用（比如「查询机器人」），以后看日志能认出来
   - **级别**：`只读` 或 `可写（一点点）`
   - **绑定站点**：可不选。选了某个站，这串令牌就只能看、只能操作这一个站，别的站它连名字都看不到；不选就是全局令牌。程序直接调接口时传 `site_id`，数字（`1`）或字符串（`"1"`）都认，都会正确绑定，不会被当成全局令牌
   - **过期日期**：可不填；填了就是那天过完失效
4. 生成后**只有那一次能看到明文**，当场复制走。库里只存 hash，丢了只能重发。

### 什么时候该绑定站点

把某一个站单独交给一个 AI 工具、一个客户、一个外包的时候，就绑定到那个站。它就算被人拿走，也摸不到你别的站。自己用、要管整台机器，就不绑定（全局）。

**绑定后它到底能碰什么**：默认拒绝，只放行跟这一个站有关的接口——站点列表、证书列表、给这个站建备份、申请/续期这个站的证书，以及不含站点数据的系统负载。数据库清单、备份记录、计划任务、操作日志、回收站、Docker、面板设置这些，站点令牌一律访问不了（回 403）。以后面板新增接口，默认也对站点令牌关闭。

---

## 三、怎么调

两种写法都认，随便挑一个：

```
X-API-Token: sanyi_xxxxxxxxxxxxxxxx
```

```
Authorization: Bearer sanyi_xxxxxxxxxxxxxxxx
```

### 例子

```bash
# 查所有网站
curl -H "X-API-Token: sanyi_xxx" http://你的IP:8888/api/sites

# 查数据库列表
curl -H "X-API-Token: sanyi_xxx" http://你的IP:8888/api/databases

# 查系统概况（CPU、内存、磁盘）
curl -H "X-API-Token: sanyi_xxx" http://你的IP:8888/api/system/overview

# 让它建一份备份（要"可写"级别）
curl -X POST -H "X-API-Token: sanyi_xxx" \
     -H "Content-Type: application/json" -d '{}' \
     http://你的IP:8888/api/backups

# 续一张证书（要"可写"级别）
curl -X POST -H "X-API-Token: sanyi_xxx" http://你的IP:8888/api/ssl/12/renew
```

### 带不带 `/v1` 都行

接口有版本化前缀：`/api/v1/sites` 和 `/api/sites` 是**同一套逻辑**，效果一模一样。新接的东西建议写 `/api/v1`，以后真要出新版本能平滑过渡；老脚本一个字不用改。

### 机器可读的接口描述（OpenAPI）

不想一条条看文档，直接把这份扔给工具：

```bash
curl http://你的IP:8888/api/v1/openapi.json -o sanyi-panel-openapi.json
```

- 标准 OpenAPI 3.0.3，Postman / Apifox / 各种 SDK 生成器都认，导入就能看到参数、必填、返回结构和每个接口会出哪些码
- **不用令牌就能拉**（工具得先拿到描述才谈得上接）；里面不带版本号也不带任何密钥
- 里面有 `x-error-codes` 一栏，就是第四节那张表的机器版

---

## 四、返回长什么样

统一是 JSON，**先看 `code`**：

```json
{"code": 0, "msg": "ok", "data": {...}}
```

有两层状态，各管各的：

- **HTTP 状态码**：给标准客户端、网关、监控看，跟全网习惯一致（401/403/429…）。
- **body 里的 `code`**：给读 JSON 的程序一个稳定数字，不会因为中文文案改了就变。

| code | 名称 | HTTP 状态 | 意思 | 你该怎么办 |
| --- | --- | --- | --- | --- |
| 0 | ok | 200 | 成功 | 读 `data` |
| 2 | need_confirm | 200 | 同名文件已存在，等你再点一次确认（页面专用） | 加 `X-Sanyi-Overwrite: 1` 头重发，或换个名字 |
| 1000 | biz_error | 200 | 通用业务错误：没细分的那种 | 读 `msg`，那是中文原因 |
| 1001 | unauthorized | 401 | 没带令牌，或令牌无效、过期、被吊销 | 检查令牌，重新生成 |
| 1003 | forbidden | 403 | 认证通过了但权限不够（只读要写、路径被封、跨站点） | 换更高级别令牌，或人到面板点 |
| 1004 | rate_limited | 429 | 调太快 | 等一分钟，响应头有 `Retry-After` |
| 1005 | not_found | 200 | 资源不存在（没细分的那种） | 核对 id / 名字 |
| 1006 | conflict | 200 | 冲突：重名、已被占用 | 换个名字或先处理占用 |
| 1101 | bad_param | 200 | 参数不对：缺字段、格式错、值超范围 | 照 `msg` 改请求，原样重发没用 |
| 1102 | site_not_found | 200 | 指定的站点不存在，或这串令牌看不到它 | 核对 `site_id`；站点令牌只能看绑定站 |
| 1103 | db_not_found | 200 | 指定的数据库不存在 | 核对库名 / id |
| 1104 | job_not_found | 200 | 计划任务或备份记录不存在 | 核对 id |
| 1105 | cert_not_found | 200 | 证书不存在 | 先 `GET /api/ssl` 拿真实 id |
| 1106 | already_exists | 200 | 名字被占了 | 换个名字 |
| 1107 | port_in_use | 200 | 端口被别的程序占着 | 换端口，或先停掉占用的程序 |
| 1108 | path_denied | 200 | 路径不允许访问（越界、系统目录） | 只传站点目录内的相对路径 |
| 1109 | too_large | 200 | 文件或请求体太大 | 按返回里的限额减小后重发 |
| 1110 | state_conflict | 200 | 当前状态不允许：正忙、任务在跑、已在申请中 | 等它跑完再调，别重试打转 |
| 1111 | dependency_failed | 200 | 依赖的活儿没干成：nginx、systemd、acme、数据库 | 读 `msg`，多半得人到面板看日志 |
| 1112 | read_only | 200 | 面板设成了「只给人看」，写操作被拦 | 让管理员到设置里关掉，或改用读接口 |
| 1113 | busy | 503 | 等全局数据锁超时：另一件活儿占着锁超过 15 秒没放手 | 按 `Retry-After` 隔几秒重试；一直这样就去看面板日志 |
| 2000 | internal_error | 200 | 服务器内部错误（磁盘满、写不进去这类） | 看面板日志，这不是你调用的问题 |

> 老版本里 `code=1` 是通用业务错误，现在正式编号是 1000，**两者是一回事**，老脚本不用改。
>
> 带鉴权、限流的错误（1001/1003/1004）HTTP 状态码是真的 401/403/429；业务类错误一律 HTTP 200，只看 `code`，这样老前端不会因为状态码变了集体报错。

---

## 五、限制

- **每分钟 120 次**，按令牌各算各的。超了回 429，带 `Retry-After: 60`。
- 令牌吊销后**立刻**失效，不用重启面板。
- 账号列表、令牌列表这两类接口，令牌**读都不给读**（里面有密码 hash 和钥匙本身）。
- 路径写错（比如 `/api/system/disk` 压根不存在）回的是 **HTTP 404 + `code=1005`** 一句中文，不会跳登录页。

---

## 六、出事了怎么办

| 情况 | 怎么办 |
| --- | --- |
| 令牌泄露了 | 设置页点「吊销」，立刻失效；再生成新的 |
| 忘了令牌 | 看不到了，只能重新生成（库里有 hash，翻不出明文） |
| 想收窄权限 | 删掉「可写」的，换发「只读」的 |
| 想知道谁在用 | 设置页「钥匙用在哪了」有逐条明细和按天、按租户的用量；每一列都记：谁、几点、哪个口子、成没成、从哪个 IP 来 |
| 想知道某个客户这月用多少 | `GET /api/tokens/usage?days=30`，按租户汇总 |
| 想知道具体哪一次 | `GET /api/audit?tenant=客户名&page=1&page_size=50` |

审计账**只留最近 3000 条**，装满顶掉最老的。要长期留档，隔段时间把 `/api/audit` 拉下来自己存。

---

## 六点五、查账用哪两个接口

这两个只在面板上给人看：令牌调不了它们（`/api/audit`、`/api/tokens/usage` 不在 API 白名单里），因为它们本身就是账本，能读就等于能改。

`GET /api/audit`

| 参数 | 说明 |
| --- | --- |
| `page` / `page_size` | 分页，不给就只回最近 100 条 |
| `source` | `api`（目前只有这个） |
| `actor` | 按**叫啥名**模糊筛，例如 `审计测试钥匙` |
| `tenant` | 按租户精确筛，例如 `张三`；全局钥匙的租户是 `整机` |

返回 `data.items`，最新的在最前面，每条长这样：

```json
{
  "id": 3, "at": "2026-12-19 16:26:42",
  "source": "api", "actor": "api:审计测试钥匙", "token": "sanyi_7DNfgdDf",
  "tenant": "整机", "method": "POST", "path": "/api/sites",
  "status": 403, "cost_ms": 12, "ip": "127.0.0.1",
  "note": "只读令牌想写"
}
```

`status` 是 HTTP 状态码；`note` 是被拒时的原因（超频、越出站点范围、只读想写……），成功时为空。
**被拒的也会记**——有人拿废钥匙撞门，最该看见的就是这些 401。

`GET /api/tokens/usage?days=7`

`days` 只能是 1~30。返回三块：`tokens`（每串钥匙的终身累计 `calls`、今天 `today`、窗口内 `window`、按天 `daily`）、`tenants`（按租户汇总，全局钥匙算「整机」）、`daily`（逐日合计，缺的日子补 0）。

> 按天计数只留最近 30 天，`calls` 是终身累计、永不清理。

---

## 七、现在能调的接口（查的部分）

| 接口 | 说明 |
| --- | --- |
| `GET /api/sites` | 网站列表 |
| `GET /api/databases` | 数据库列表 |
| `GET /api/system/overview` | 系统概况 |
| `GET /api/system/monitor` | 实时负载 |
| `GET /api/system/processes` | 进程 |
| `GET /api/backups` | 备份列表。带 `page` / `page_size` 就分页返回（`items`/`total`/`page`/`page_size`/`has_more`），不带就一次给全部并附 `total`；`orphans`（盘上有、台账里没有的包）不管分不分页都带上 |
| `GET /api/backups/export?ids=3,5` | 把勾的几份备份打成一个 zip 直接下载（一次最多 50 份；文件已经不在本机的，会在包里留一张「缺失的备份.txt」写清缺哪份） |
| `GET /api/databases/{id}/tables` | 这个库里有哪些表（`db` 库名、`tables` 表名数组；视图不算在内）。外部库直接拒，因为本机上没有它的文件 |
| `GET /api/cron` | 定时任务列表 |
| `GET /api/db-backups` | 数据库自动备份计划（带每个库已备份几份、占多大） |
| `GET /api/db-backups/{id}/files` | 某个库已经导出来的 SQL 清单 |
| `GET /api/storage` | 六类去处各占多大（`site`/`db`/`dbsite`/`trash`/`logs`/`phplogs`）+ 合计 + 这块盘用了多少 + 两个上限 + 备份占盘百分比 |
| `GET /api/ssl` | 证书列表（看得到到期时间） |
| `GET /api/firewall` | 防火墙规则（只读，规则目前只是记账） |
| `GET /api/docker` | 容器列表 |
| `GET /api/settings/logs` | 登录 / 操作日志 |
| `GET /api/guard/status` | 这台机器上有没有不归面板管的站和库 |
| `GET /api/backups/encryption/check` | 加密体检（只读）：`verdict`（`ok`/`warn`）、`summary`（一句话结论）、`issues`（人话清单，每条带 `level`：`warn` 要处理、`info` 只是提醒）、`packages`（盘上每个包是否加密、哪把钥匙的指纹、打不打得开）、`foreign_packages`（别的钥匙做的包，现在打不开）、`has_key`/`key_mode`/`fingerprint`。只吐结论不吐钥匙，所以不用再输密码 |
| `GET /api/backups/encryption` | 备份加密的状态：`enabled`（以后做不做加密）、`has_key`、`fingerprint`/`short`（钥匙指纹，用来对两台机器是不是同一把钥匙）、`encrypted_packages`/`plain_packages`（盘上加密包和明文老包各几份）、`key_file`（钥匙文件在哪） |
| `GET /api/quota` | 当前登录人的额度和用量（站点管理员用）：`unlimited`、`quota_sites`/`sites_used`/`sites_left`/`sites_over`、`quota_disk_mb`/`disk_used_str`/`disk_limit_str`/`disk_left_str`/`disk_over`、`quota_traffic_gb`/`traffic_used_str`/`traffic_limit_str`/`traffic_over`。三个上限都是 0 表示不限；流量只统计不掐站 |
| `GET /api/help` | 面板自带的说明书。不带参数给章节目录，`?topic=5.3` 给那一节原文（含正文），`?q=备份` 按关键词搜。**AI 不确定某个按钮干什么时先查这个，别猜** |

写接口：`POST /api/backups`、`POST /api/ssl/apply`、`POST /api/ssl/{id}/renew`、`POST /api/ssl/{id}/sync-names`（按证书文件里实际覆盖的名字改台账，读不出文件就拒；回 `{domains, note}`）、`POST /api/diagnose`，
外加数据库自动备份这四条：

| 接口 | 干什么 |
| --- | --- |
| `POST /api/db-backups` | 加一条自动备份（`db_name`、`timing` 五段 cron、`keep` 1–60、`enabled`） |
| `POST /api/db-backups/{id}` | 改这条（周期、份数、开关；绑定的库不能改，要换库删了重建） |
| `POST /api/db-backups/{id}/run` | 立即导一份，不用等到点 |
| `DELETE /api/db-backups/{id}` | 删计划。**导出来的文件不删** |

站点自动备份不开新接口，走改站点那条（`PUT /api/sites/{id}`，管理员）：传 `adv_auto_backup`（1 开 / 0 关）、`adv_auto_backup_timing`（五段 cron，默认 `30 4 * * *`）、`adv_auto_backup_keep`（1–30，默认 3）就设上了。站点对象里带台账：`auto_backup_last_run` / `auto_backup_last_ok` / `auto_backup_last_err` / `auto_backup_last_file` / `auto_backup_last_size` / `auto_backup_runs` / `auto_backup_fails`，上一次没备成的原因就在 `auto_backup_last_err`。

`POST /api/backups/{id}/restore` 可以带一个可选的 `{"clear_extra":1}`：自选包恢复时，把站点目录里"包里没有"的文件也挪进回收站（默认 0 = 留着不动）。`.well-known`（证书验证目录）和 `.user.ini` 永远不动；挪走的东西都在回收站里，能捞回来。

数据库挑表导出一条（admin）：

| 接口 | 干什么 |
| --- | --- |
| `POST /api/databases/{id}/export` | 挑表导出一份 `.sql`。`tables` 不传或空 = 整库；`dir` 不传 = 落到面板备份目录并记一条备份（`kind` 是 `dbexport`，页面上能下载）；`dir` 传了就落到那个目录、不进台账；`name` 可自定义文件名（不带 `.sql` 会自动补）。表名只认这个库真实存在的，写错当场拒；导出来的 `.sql` 面板不提供一键恢复，用命令行 `source` 或 phpMyAdmin 导回去 |

| `POST /api/backups/{id}/check` | **试恢复**：只读地把包顺着读一遍，不解压、不落盘、不动任何文件，告诉你这份包恢复出来是什么样。返回 `verdict`（`ok`/`warn`/`bad`）、`kind`（`full`/`selective`/`unknown`）、`files`/`dirs`/`links`/`bytes`/`bytes_text`、`sites`、`databases`、`confs`、`cert_keys`、`has_store`/`has_manifest`、`free`/`free_text`、`notes`（恢复会发生什么）。空包、断包、越界路径、解不开占不下这四种直接判 `bad`；`.sql` 导出文件会当场告诉你"这不是整站包" |

备份加密这四条（都是 admin，**每一条都要带当前登录密码 `password`**）：

| 接口 | 干什么 |
| --- | --- |
| `POST /api/backups/encryption/code` | 把钥匙编成「迁移码」给你。返回 `code`（形如 `SYBK1-XXXX-XXXX-…`）、`fingerprint`/`short`。**这串就是钥匙本体**，谁拿到谁能解开所有备份包，别写进工单、别贴群里 |
| `POST /api/backups/encryption/import` | 导入迁移码（`code`）。换机器、重装用这个把老包救回来。本机已经有一把不同的钥匙时，必须再传 `confirm=1`，否则当场拒并告诉你旧钥匙指纹——换钥匙意味着旧包全部打不开，不能手滑就换 |
| `POST /api/backups/encryption/toggle` | 加密开关（`enabled` 取 `1`/`0`）。只管"以后做的包"：关掉不会把已有的加密包变成明文，也不会让它们打不开 |
| `GET /api/backups/encryption` | 见上面读接口那一条 |

包在盘上是密文（AES-256-GCM 分块，1MB 一块，包头带魔数和钥匙指纹）；`GET /api/backups/{id}/download` 和 `GET /api/backups/export` 出去的都是**解好的明文 tar.gz**，跟以前一样能直接 `tar xzf`。老明文包不受影响，照样能恢复。

存储占用这两条（都是 admin）：

| 接口 | 干什么 |
| --- | --- |
| `POST /api/storage/cap` | 存上限。`site_mb`、`db_mb` 单位 MB，`0` = 不限，不传 = 保持原样；存完当场按新上限清一遍 |
| `POST /api/storage/clean` | 立刻按现有上限清一遍。`key` 取 `site`（整站包）、`db`（数据库导出）、`all` |

`GET /api/storage` 返回的每一项都带 `cap_mb`/`cap_str`/`over`/`auto`：后面三个告诉你这类有没有上限、超没超、是不是"自己会清"的那种（两个回收站不设上限，靠寿命自动清）。

停用上一版留下的旧配置两条（都是 admin）：

| 接口 | 干什么 |
| --- | --- |
| `GET /api/sites/orphans` | 列出台账里对不上的 `sanyi-*.conf`（`items`：`file`/`site`/`path`），顺带报 nginx 现在校验过不过（`nginx_ok`/`nginx_msg`） |
| `GET /api/sites/orphans/dirs` | 列出网站目录里台账没有对应站点/应用的东西（重装、搬站、手删目录之后留下的）：`items` 每项给 `name`/`path`/`is_dir`/`size`/`size_str`/`entries`，按占用从大到小排；面板自己的 `.sanyi-*` 目录不算 |
| `POST /api/sites/orphans/dirs/purge` | 把上面列出的这些删掉（**真删，删了找不回来**，备份里也没有）。删之前会再确认一次台账，刚被登记成站点的会跳过；回 `removed`/`freed`，删不掉的会点名 |
| `POST /api/sites/orphans/disable` | 把这些配置改名成 `.off-时间戳`（**不删文件**，随时能改回来），再校验、重载 nginx；返回 `moved` 和 `files` |
| `GET /api/cron/orphans` | 列出系统里还在、台账已经没有对应任务的定时片段（`/etc/cron.d/sanyi-cron-<id>`）：`items` 每项 `id`/`path`/`timing`/`command`，另有 `dir`。只认面板自己写的那些（文件名前缀 + 文件头那句话都对得上），别人放的不碰 |
| `POST /api/cron/orphans/purge` | 删掉这些片段和它们的「上次执行」小文件；删不掉会点名（cron 还在照它跑）。回 `removed` |
| `GET /api/sites/orphans/isolation` | 列出站点隔离留下、台账已经不认的三样东西：独立运行池文件、专用账号 `sw_*`、私有临时/日志目录。`items` 每项 `kind`（`pool`/`user`/`tmpdir`/`logdir`）/`name`（站名变成系统名后的键）/`path`/`ver`。共享身份账号 `sw_shared` 和台账里还有的站一律不算。另外：上一次清理时池删了、php-fpm 却没重新加载成的，调这个接口会顺手补一次（没有待补的时候什么都不做） |
| `POST /api/sites/orphans/isolation/purge` | 先删池文件并让对应版本的 php-fpm 重新加载，再删私有目录，最后删账号（顺序反了 `userdel` 会说正在使用）；回 `removed`，清不掉的会点名。**网站文件不动** |

`disable` 要改系统 nginx 里的文件，所以走系统操作保护那三档：「只看不动」直接回错误码 1；
「改前确认」第一次回 `code=2`，带上 `X-Sanyi-Confirm: 1` 再来才动手，并在操作日志里留一条「确认系统改动」。
nginx 校验不过会把这次改过名的全部改回原名（错误码 1），不会留下半停用的状态；
台账里刚建了同名站的配置会跳过不动，返回的 `moved` 会比扫出来的少。

老站一次改成各自独立运行这两条（都是 admin）：

| 接口 | 干什么 |
| --- | --- |
| `POST /api/sites/isolate-all` | 把还开着 PHP、但没跑在自己身份上的站，一批改成各自独立（各自的系统账号 + 自己的 php-fpm 池 + 站点目录交给它自己）。只占坑就回话：`started` 告诉你起没起、`total` 是这一批要改几个；没有要改的回 `started:false` 加一句原因 |
| `GET /api/sites/isolate-all/job` | 看这一批跑到哪了：`running`/`stage` 是进度，跑完 `result` 里逐站有账——`done` 是改好的站名，`failed` 每项带 `name` 和 `reason` |
| `POST /api/sites/shared-identity` | 把 PHP 从一个「不能登录的专用系统账号」跑起来，跟网页服务器分开（整机一次的事）。只占坑就回话：`started` 说明起没起；没装 PHP 或已经拆过会回 `started:false` 加一句原因。网站不停 |
| `GET /api/sites/shared-identity/job` | 看这一趟跑到哪了：`running`/`stage` 是进度；跑完 `result` 里有 `pools`（换了身份的池文件）、`sites`（属主交过去的站）、`failed`（每项 `name` + `reason`）和 `note`（这台机器没有 setfacl 时的兜底说明） |
| `POST /api/trash/empty` | 清空回收站。删不掉的条目会留在台账里并如实说明（`removed` 清掉几条、`kept` 还剩几条），不会删了记录把东西藏在磁盘上 |
| `POST /api/trash/orphans/purge` | 清掉"磁盘上有、回收站台账里没有"的条目（从旧备份恢复过台账、或删到一半被中断留下的），这类东西页面上看不到、30 天自动清理也碰不到。回 `removed` 条数与 `freed` 字节数 |
| `POST /api/sites/{id}/repair-dir` | 台账里还有这个站、服务器上它的目录却不见了（搬机器只搬了台账、有人手删过）：给这个站**补一个空目录**，属主/属组按它自己的身份来。只建壳、不动任何已有文件；目录已经在就回 `repaired:false` 加一句原因，根目录没填的直接拒绝。补完 `repaired:true` 与 `root`（补在哪） |

这一批是**一站一站**改的：某台失败只记在它自己名下，后面的照旧走完。失败的那台当场把池和账号撤掉、台账退回没独立，不会留「界面说独立、机器上还共用」的状态。改的过程中建站、改站、删站会排队等着（都在改同一批目录的属主），所以别在它跑的时候去建站。

装 PHP 版本这两条（都是 admin，装包要走系统操作保护那三档）：

| 接口 | 干什么 |
| --- | --- |
| `GET /api/php/install` | 能装哪些版本：`candidates`（版本、装没装、跑没跑、源里有没有、装它要哪些包）+ `job`（四步进度）+ `pkg_manager` + `source_hint` |
| `POST /api/php/install` | 开装。只收 `{"version":"8.2"}`，立刻返回，装包在后台跑，进度用上面那条查 |

| `POST /api/capacity/preview` | 算内存账，只算不写：填 `{"total_gb":64,"cores":32,"sites":10}`（`total_mb` 也行，`cores`/`sites` 可不填），回车会怎么分（系统/余量/PHP/数据库各多少、buffer pool 和连接数建议）以及每个 PHP 池能开几个进程。**不读这台机器的真实内存、不改任何配置**，面板「PHP 设置」页那张账本用的是同一套算法 |
| `GET /api/capacity/db` | 数据库这块的实情，三个数分开给：账上要多少（`pool_want`/`conns_want`）、配置文件里写着多少（`file_pool_mb`）、数据库现在跑着多少（`live_pool_mb`）。`applied` 是把「跑着的」和「账上的」比出来的，差 5% 内算对上；`need_restart` 为真表示文件改了但还没重启 |
| `POST /api/capacity/db/apply` | 把账上的 `innodb_buffer_pool_size` 和 `max_connections` 写进正在用的那份 cnf 的 `[mysqld]` 段。写前备份、写后拿 `mariadbd --help` 预演，读不了就还原。**不重启**，重启后生效 |
| `POST /api/capacity/db/restart` | 重启数据库让新值生效（会断开所有站点几秒）。起不来会把配置还原再起一次，不让机器停在连不上数据库的状态 |

应用托管（反代纳管）这几条，也是 admin：

| 接口 | 干什么 |
| --- | --- |
| `GET /api/apps/orphans` | 列出机器上还留着、面板已经不认的应用服务（删应用没卸干净、改回「自己跑」时卸载失败、从旧机器搬过 systemd 目录）：`items` 每项给 `name`/`unit`/`active`/`running`/`enabled`/`in_ledger`（台账里还有这条应用、只是改成自己跑了）/`dangling`+`link`（单元文件已经不在、只剩开机自启的那条软链）/`user`/`user_exists`。没跑 systemd 的机器上 `active` 回 `unknown`，不编成「没在跑」 |
| `POST /api/apps/orphans/purge` | 把上面列出的清掉：停服务、取消开机自启、删单元文件、`daemon-reload`、删专用账号（只剩软链的那种只删链接、reload、删账号）；**程序文件不动**。清之前会再确认一次台账，刚被改回「面板管着」的会跳过；回 `removed`，清不掉的会点名说原因 |
| `GET /api/apps` | 列出所有应用：名字、域名、路径、后端地址、`up`（本机端口通不通） 。`kind` 区分 `proxy`（原生程序）和 `container`（容器） |
| `POST /api/apps` | 建一条反代：`{"name":"api","domain":"api.example.com","path":"/","target":"3000"}`。后端只认 `127.0.0.1:端口`，端口 1024 以上且不能是面板端口/80/443；域名撞了当场拒。配置发不出去就不记台账。可选 `"db":"库名"`：必须是 `/api/databases` 里有的库，建完把连接参数写进程序目录的 `sanyi-db.env`。端口已被别的程序占着照建，`msg` 里会说清 。要建容器型就带 `"kind":"container"`：`image`（镜像，如 `nginx:alpine`）、`ctr_port`（容器里程序听的端口）、可选 `mem_mb`（内存上限 MB）、`volumes`（`["/www/myapp/data:/data"]`，宿主目录只许在 /www /opt /srv /home 下）、`env`（`["TZ=Asia/Shanghai"]`）。这时 `target` 是「本机暴露端口」，留空由面板挑。容器型是后台干的：立刻回 `{"job":true,"key":"app:名字"}`，进度查 `GET /api/docker/job`；拉镜像、起容器、发配置任一失败都会把容器和反代一起撤掉，不留半截。容器一律只绑 `127.0.0.1`、`--restart unless-stopped`、名字 `sanyi-app-<应用名>` |
| `GET /api/apps/{id}/health` | 应用体检，四项：配置在不在、后端回不回话、进程谁管、库通不通。后端那项按应用的路径真发一次本机请求，连不上判 bad（访客见 502）、5xx 判 bad（程序在跑但一直报错）、4xx 判 warn、200 判 ok；进程那项看 `restarts`，三次以上降一档。结论 `items[]` 每项有 `status`（`ok`/`warn`/`bad`）、`label`、`detail`、`fix` |
| `GET /api/apps/{id}/deliver` | 应用交付清单，回答"能不能交给别人用"。七项只读检查：机器重启自己回来（`[Install]` 段有没有 `WantedBy=multi-user.target`，systemd 里是不是 enabled）、崩了自动拉起（`Restart=`）、出事能看日志（输出进没进 journal）、独立账号且不是 root（`User=`、账号在不在）、内存有上限（`MemoryMax=`）、只绑 `127.0.0.1`、域名进得来（反代片段在不在 + `nginx -t` 过没过）。`verdict` 取 `ok`/`near`/`no`，`summary` 一句人话，`items[]` 形状同体检，另带 `health`（那一刻的体检摘要）。进程没交给面板管的应用只给三条：一条说清五件事都做不到，加绑定和配置 |
| `GET /api/apps/{id}/db` | 这条应用挂的库和参数文件在哪：`db`/`file`/`file_exists`/`host`/`port`/`name`/`user`/`external`。**不回密码**，密码只写在 `sanyi-db.env` 里 |
| `POST /api/apps/{id}/db/rewrite` | 按现在的台账把 `sanyi-db.env` 重写一遍（换了库、文件被删了、密码改过之后用） |
| `POST /api/apps/{id}/update` | 改一条：`domain`、`path`、`target`、`run`/`command`/`workdir` 都能改，**名字不给改**（单元名、专用账号、nginx 配置文件名都绑在名字上）。只改域名/路径/端口时不碰 systemd；从「自己跑」改成「面板管着」会装服务，反过来会撤服务；纳管状态下改命令会按新命令重写单元并重起。 。容器型的改是重建容器：镜像、端口、卷、环境变量在容器跑起来之后改不了，只能重建；重建失败会按旧参数把容器起回来，`env` 留空等于保持不动（页面不回显值，里面常有密码） |
| `POST /api/apps/{id}/delete` | 删一条：先从 nginx 摘配置并重载，成功后才删记录 |
| `POST /api/apps/{id}/republish` | 按台账重发配置（换了证书、改了路径之后用） |
| `GET /api/apps/{id}/service` | 看这条应用的进程状态。`managed` 表示面板管不管它的进程；管的话 `state` 里有 `active`/`sub`/`pid`/`mem_mb`/`restarts`（自动拉起过几次，>0 说明它崩过） 。容器型的多一个 `container`：`exists`/`running`/`status`/`restart`/`mem_mb`/`image`/`ports`/`binds`，起停重启走 docker，日志同样走 `/service/logs` |
| `POST /api/apps/{id}/service/{action}` | 启停进程，`action` 取 `start`/`stop`/`restart`。只在应用是「面板托管」时可用 |
| `GET /api/apps/{id}/service/logs` | 最近日志，`?lines=200`（夹在 1~500 之间），走 journald |
| — | 上面三条要配 `POST /api/apps` 里的 `"run":"service"`：同时要传 `command`（第一个词必须是可执行文件的**绝对路径**，不许带换行、`%`、`$`）和 `workdir`（只能在 `/www`、`/opt`、`/srv`、`/home` 下面）。不传 `run` 等于 `"manual"`，面板只做反代不管进程 |

首页「今天要做什么」那几条提示，可以让人先在页面上收起来，也有接口：

| 接口 | 干什么 |
| --- | --- |
| `POST /api/todos/dismiss` | 这条先不管。`{"key":"cert-none"}`。返回 `until`（忽略到哪天，含当天）和 `days`（压了几天）。`key` 是页面上那条提示自带的稳定标识，别自己编；照现在的口径，会出事的压 1 天、该做没做的压 7 天，不收"永久不提醒" |
| `POST /api/todos/restore` | 一次全放出来，清空忽略清单。忽略清单是整台面板一份，所以这两条只有管理员能调 |

注意：收起只影响首页显不显示，判断照算——`/api/selfcheck`、`/api/alerts` 这些该报的照样报。

`job.steps` 四步固定是 `check` → `install` → `start` → `verify`，每步带 `state`（`wait`/`run`/`ok`/`fail`/`skip`）、`note`（失败时是系统原话）、`at`（什么时候到的这一步）。`job.ok`：`1` 成、`-1` 没成、`0` 还没结果。面板重启会把没跑完的那次标成 `-1` 并说明中断原因，不会一直转圈。

源里没有这个版本、或者已经装着在跑，都会拒绝并说明原因（错误码 1，`msg` 里是把命令都写好的大白话）；装包只从这台机器**现有**的软件源里取，不会替你加第三方源。

`timing` 只认 `*`、数字、`a-b`、`*/n` 和逗号并列，不认 `mon`/`jan` 这类英文缩写（写错直接回 1101，不会静悄悄存下一条永远不跑的计划）。

---

## 八、列表分页

网站、数据库、备份、证书、定时任务这些列表，都支持分页。

**不带分页参数**：跟以前一样，直接返回整个数组，老脚本和面板前端不受影响：

```bash
curl -H "X-API-Token: sanyi_xxx" http://你的IP:8888/api/sites
# data 就是数组：[{...}, {...}]
```

**带 `page` 参数**：返回分页信封，里面有总数和当前页：

```bash
curl -H "X-API-Token: sanyi_xxx" \
  "http://你的IP:8888/api/sites?page=2&page_size=10"
```

```json
{
  "items": [ { "...": "当前页这几条" } ],
  "total": 23,
  "page": 2,
  "page_size": 10,
  "has_more": true
}
```

参数说明：

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `page` | 无（不带就不分页） | 第几页，从 1 开始 |
| `page_size` | 20 | 每页多少条，最大 200，再大也只给 200 |

单站点令牌分页时，`total` 是它能看到的条数（绑定站就 1 个），不会把别的站算进去。

---

## 九、MCP 接入（让 Claude / Cursor 直接挂）

面板内置了 MCP（Model Context Protocol）端点。支持 MCP 的 AI 工具（Claude Desktop、Cursor 等）配一个地址和令牌，就能直接让 AI 帮你查站、建备份、申请证书，不用你自己去拼接口。

### 接入信息

- **地址（URL）**：`http://你的IP:8888/mcp`
- **传输方式**：Streamable HTTP（JSON-RPC 2.0，POST）
- **认证**：跟 REST 用同一套 API 令牌，请求头带 `Authorization: Bearer sanyi_xxx`
- 只读令牌只能调查询工具；建备份、申请证书这两个写工具要 `可写` 级别
- 单站点令牌在 MCP 里照样只看得到、操作得了绑定的那一个站

### Claude Desktop 配置

打开 Claude Desktop 的配置文件（菜单里 Settings → Developer → Edit Config），在 `mcpServers` 里加一段：

```json
{
  "mcpServers": {
    "sanyi-panel": {
      "type": "http",
      "url": "http://你的IP:8888/mcp",
      "headers": {
        "Authorization": "Bearer sanyi_你的令牌"
      }
    }
  }
}
```

### Cursor 配置

Cursor → Settings → MCP → Add new server，类型选 HTTP/URL，填：

- URL：`http://你的IP:8888/mcp`
- Header：`Authorization: Bearer sanyi_你的令牌`

### 挂上之后 AI 能干什么

| 工具名 | 读/写 | 作用 |
| --- | --- | --- |
| `list_sites` | 读 | 列出能看到的网站 |
| `get_site` | 读 | 按名字查一个网站详情 |
| `list_databases` | 读 | 列出数据库（名字、账号、地址、大小；**不带密码**，站点令牌不返回全局清单） |
| `list_cron` | 读 | 列出定时任务（站点令牌不返回全局清单） |
| `list_ssl` | 读 | 列出证书 |
| `create_backup` | 写 | 给指定网站建备份，后台跑 |
| `get_backup_status` | 读 | 查备份进度 |
| `backup_encryption_health` | 读 | 备份加密体检：钥匙在不在、权限对不对、哪些包现在打不开、有没有明文老包、开关关没关。只出结论不吐迁移码 |
| `apply_cert` | 写 | 给域名申请证书，后台跑 |
| `get_ssl_status` | 读 | 查证书申请进度 |

**排查用的三个只读工具**（发过一次网页之后至少得会看）：

| 工具名 | 读/写 | 作用 |
| --- | --- | --- |
| `system_health` | 读 | 这台机器的 CPU、内存、磁盘、开机多久。说「网站慢」先看这里 |
| `site_probe` | 读 | 从服务器上真打开一次某个站，看通不通、返回几号状态、多久、多大 |
| `site_files` | 读 | 列一个网站目录里的文件（只一层），确认文件在不在、多大 |

**让 AI 往站上发网页的五个工具**（这就是「AI 做网站，直接推进面板」那条路）：

| 工具名 | 读/写 | 作用 |
| --- | --- | --- |
| `ai_site_rules` | 读 | 先问这个站收什么样的包：最大多少、几个文件、哪些不收、开关是不是开着 |
| `ai_check_package` | 写 | 传个 zip 上来先检查、不发布，告诉你哪儿不对、跟线上差哪些文件 |
| `ai_publish` | 写 | 把 zip 发上来。**提交完要有人在面板点确认才真上线**（除非这个站开了自动发布） |
| `ai_deploy_status` | 读 | 查到哪一步了：排队、备份、换文件、验证、成没成 |
| `ai_versions` | 读 | 现在跑哪一版、能退回哪几版 |

发网页这套光有 `write` 级令牌不够也行不通：还有一个专门给 AI 用的 `deploy` 级令牌，只能碰绑定的那一个站的发布，别的什么都不给。

你可以直接跟 AI 说大白话，比如「给站一建个备份」「看看证书申请到哪一步了」「把这几个网页发到 xx 站上」，它会自己选工具去调。

### 安全边界跟 REST 一样

MCP 同样**没有**删站、删库、改防火墙、装软件这些工具。AI 再怎么被提示词绕，也没有这些接口可调用。能改东西的只有建备份、申请证书、发网页三类：前两个在后台跑，发网页必须有人点确认。
