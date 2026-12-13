# 三亿控云 · 对外 API 说明

给人看的，也是给你那个 AI 助手看的。照着填就能用。

---

## 一、这玩意儿是干啥的

让别的程序（监控、脚本、AI 助手）能查你的面板，不用把登录密码交出去。

**一句话记住边界**：它能看，能干四件小事，改不了任何要紧的东西。

| 能不能 | 具体 |
| --- | --- |
| ✅ 能查 | 网站列表、数据库列表、磁盘和负载、日志、证书到期、系统概况 |
| ✅ 能做四件小事 | 建一份备份、申请证书、续期证书、生成诊断包 |
| ❌ 做不了 | 删站、删库、装软件、改防火墙、改用户、改设置、传文件、改定时任务 |

做不了的那些，必须人在面板上亲手点。原因不复杂：人删错会犹豫，AI 删错不会，还会用很客气的语气回一句"已完成"。

---

## 二、怎么拿到令牌

1. 面板 → 设置 → **对外 API（给别的 AI 或程序用）**
2. 点「生成一串令牌」
3. 填三样：
   - **名字**：给谁用（比如「查询机器人」），以后看日志能认出来
   - **级别**：`只读` 或 `可写（一点点）`
   - **过期日期**：可不填；填了就是那天过完失效
4. 生成后**只有那一次能看到明文**，当场复制走。库里只存 hash，丢了只能重发。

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

---

## 四、返回长什么样

统一是 JSON，**先看 `code`**：

```json
{"code": 0, "msg": "ok", "data": {...}}
```

| code | 意思 | 你该怎么办 |
| --- | --- | --- |
| 0 | 成功 | 读 `data` |
| 1 | 业务上没成 | 读 `msg`，那是中文原因 |
| 2 | 需要人确认（改前确认档位） | 面板网页会弹确认；API 调用一律按拒绝处理，别重试 |
| 401 | 未登录 / 令牌无效或过期 | 检查令牌、重新生成 |
| 403 | 这个接口不给 API 用 | 换成人到面板上点 |
| 429 | 调太快 | 等一分钟 |

---

## 五、限制

- **每分钟 120 次**，按令牌各算各的。超了回 429，带 `Retry-After: 60`。
- 令牌吊销后**立刻**失效，不用重启面板。
- 账号列表、令牌列表这两类接口，令牌**读都不给读**（里面有密码 hash 和钥匙本身）。

---

## 六、出事了怎么办

| 情况 | 怎么办 |
| --- | --- |
| 令牌泄露了 | 设置页点「吊销」，立刻失效；再生成新的 |
| 忘了令牌 | 看不到了，只能重新生成（库里有 hash，翻不出明文） |
| 想收窄权限 | 删掉「可写」的，换发「只读」的 |
| 想知道谁在用 | 设置页那一列有调用次数和最后使用时间；写操作在操作日志里有记录，作者显示成 `api:令牌名` |

---

## 七、现在能调的接口（查的部分）

| 接口 | 说明 |
| --- | --- |
| `GET /api/sites` | 网站列表 |
| `GET /api/databases` | 数据库列表 |
| `GET /api/system/overview` | 系统概况 |
| `GET /api/system/monitor` | 实时负载 |
| `GET /api/system/processes` | 进程 |
| `GET /api/backups` | 备份列表 |
| `GET /api/cron` | 定时任务列表 |
| `GET /api/ssl` | 证书列表（看得到到期时间） |
| `GET /api/firewall` | 防火墙规则（只读，规则目前只是记账） |
| `GET /api/docker` | 容器列表 |
| `GET /api/settings/logs` | 登录 / 操作日志 |
| `GET /api/guard/status` | 这台机器上有没有不归面板管的站和库 |

写接口就四个：`POST /api/backups`、`POST /api/ssl/apply`、`POST /api/ssl/{id}/renew`、`POST /api/diagnose`。
