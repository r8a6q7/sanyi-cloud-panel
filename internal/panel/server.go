// HTTP 服务器：路由表与请求分发。
package panel

import (
	"net/http"
	"path/filepath"
	"strings"
)

// ---------- 路由 ----------
func newServer() *http.ServeMux {
	mux := http.NewServeMux()

	// 版本化对外描述。公开可读，不用令牌——工具得先拉到描述才谈得上接。
	// 注意它走自己的路径，不被下面的 apiVersionAlias 改写（那个只改 /api/v1/xxx 里的业务路径）。
	mux.HandleFunc("GET /api/v1/openapi.json", handleOpenAPI)

	// 页面
	mux.HandleFunc("GET /", handleIndex)
	mux.HandleFunc("GET /login", handleLogin)
	mux.HandleFunc("POST /login", handleLoginPost)
	mux.HandleFunc("GET /logout", handleLogout)
	mux.HandleFunc("GET /agree", pageAuth(handleAgree))
	mux.HandleFunc("GET /brand/logo", handleBrandLogo)
	mux.HandleFunc("GET /api/whitelabel", apiAuth(adminOnly(apiWhiteLabelGet)))
	mux.HandleFunc("POST /api/whitelabel", apiAuth(adminOnly(apiWhiteLabelSave)))
	mux.HandleFunc("POST /api/whitelabel/logo", apiAuth(adminOnly(apiWhiteLabelLogo)))
	mux.HandleFunc("DELETE /api/whitelabel/logo", apiAuth(adminOnly(apiWhiteLabelLogoClear)))
	mux.HandleFunc("POST /api/agree", apiAuth(anyRole(apiTermsAgree)))
	mux.HandleFunc("GET /api/mail/notify", apiAuth(adminOnly(apiMailNotifyGet)))
	mux.HandleFunc("POST /api/mail/notify", apiAuth(adminOnly(apiMailNotifySave)))
	// 首页提示「先不管」：只给管理员（忽略是整块面板一份，客户不该影响别人的首页）
	mux.HandleFunc("POST /api/todos/dismiss", apiAuth(adminOnly(apiTodoDismiss)))
	mux.HandleFunc("POST /api/todos/restore", apiAuth(adminOnly(apiTodoRestore)))
	mux.HandleFunc("GET /api/mail/logs", apiAuth(adminOnly(apiMailLogs)))

	// 反馈信息：出错时攒的那点东西。生成文本谁都能用（客户踩坑最多），
	// 看清单和清空只给管理员。
	mux.HandleFunc("GET /api/feedback/text", apiAuth(anyRole(apiFeedbackText)))
	mux.HandleFunc("GET /api/feedback/recent", apiAuth(adminOnly(apiFeedbackRecent)))
	mux.HandleFunc("POST /api/feedback/clear", apiAuth(adminOnly(apiFeedbackClear)))
	mux.HandleFunc("POST /api/feedback/contact", apiAuth(adminOnly(apiFeedbackContact)))
	mux.HandleFunc("GET /dashboard", pageAuth(handleDashboard))
	mux.HandleFunc("GET /sites", pageAuth(handleSites))
	mux.HandleFunc("GET /customers", pageAuthAdmin(handleCustomers))
	mux.HandleFunc("GET /client/sites", pageAuth(handleClientSites))
	mux.HandleFunc("GET /client/renewals", pageAuth(handleClientRenewals))
	mux.HandleFunc("GET /client/help", pageAuth(handleClientHelp))
	mux.HandleFunc("GET /databases", pageAuthAdmin(handleDatabases))
	// 文件页：管理员看整个网站目录，站点管理员只看自己那个站（范围在 files_scope.go 里算）
	mux.HandleFunc("GET /files", pageAuthFiles(handleFiles))
	mux.HandleFunc("GET /logs", pageAuthAdmin(handleLogs))
	mux.HandleFunc("GET /trash", pageAuthAdmin(handleTrash))
	mux.HandleFunc("GET /backup", pageAuthAdmin(handleBackup))
	mux.HandleFunc("GET /migrate", pageAuthAdmin(handleMigrate))
	mux.HandleFunc("GET /cron", pageAuthAdmin(handleCron))
	mux.HandleFunc("GET /firewall", pageAuthAdmin(handleFirewall))
	mux.HandleFunc("GET /ssl", pageAuth(handleSSL))
	mux.HandleFunc("GET /docker", pageAuthAdmin(handleDocker))
	mux.HandleFunc("GET /apps", pageAuthAdmin(handleApps))
	// 应用托管：反代规则由面板生成、发布、启动自检补建
	mux.HandleFunc("GET /hosting", pageAuthAdmin(handleHosting))
	mux.HandleFunc("GET /php", pageAuthAdmin(handlePHP))
	mux.HandleFunc("GET /settings", pageAuthAdmin(handleSettings))
	// 使用说明：说明书编在二进制里，客户账号看不到（讲的全是管理区怎么用）
	mux.HandleFunc("GET /help", pageAuthAdmin(handleHelp))

	// API - 系统
	mux.HandleFunc("GET /healthz", handleHealthz)
	// MCP 端点：JSON-RPC over POST，给 Claude/Cursor 这类 AI 工具挂
	mux.HandleFunc("POST /mcp", mcpAuth(handleMCP))

	// 面板自更新
	mux.HandleFunc("GET /api/update/check", apiAuth(adminOnly(apiUpdateCheck)))
	mux.HandleFunc("GET /api/update/status", apiAuth(adminOnly(apiUpdateStatus)))
	mux.HandleFunc("POST /api/update/apply", apiAuth(adminOnly(apiUpdateApply)))
	mux.HandleFunc("GET /api/selfcheck", apiAuth(adminOnly(apiSelfCheck)))
	// 告警：哪里不对劲、出事了怎么通知你
	mux.HandleFunc("GET /api/alerts", apiAuth(adminOnly(apiAlerts)))
	mux.HandleFunc("POST /api/alerts/settings", apiAuth(adminOnly(apiAlertsSave)))
	mux.HandleFunc("POST /api/alerts/test", apiAuth(adminOnly(apiAlertsTest)))
	mux.HandleFunc("POST /api/alerts/scan", apiAuth(adminOnly(apiAlertsScan)))

	// 旧面板搬迁：扫描要遍历网站目录算大小、传包要解压几百 MB。
	// 两条都不碰台账主数据（接管时才写），整段豁免全局写锁。
	mux.HandleFunc("GET /api/migrate/scan", apiAuth(adminOnly(apiMigrateScan)))
	mux.HandleFunc("POST /api/migrate/adopt", apiAuth(adminOnly(apiMigrateAdopt)))
	mux.HandleFunc("POST /api/migrate/upload", apiAuth(adminOnly(apiMigrateUpload)))
	mux.HandleFunc("POST /api/migrate/import", apiAuth(adminOnly(apiMigrateImport)))
	mux.HandleFunc("POST /api/migrate/import-fleet", apiAuth(adminOnly(apiMigrateImportFleet)))
	mux.HandleFunc("GET /api/system/overview", apiAuth(anyRole(apiSystemOverview)))
	mux.HandleFunc("GET /api/system/monitor", apiAuth(anyRole(apiSystemMonitor)))
	mux.HandleFunc("GET /api/system/processes", apiAuth(adminOnly(apiSystemProcesses)))

	// API - 网站
	mux.HandleFunc("GET /api/apps", apiAuth(adminOnly(apiAppList)))
	// 台账里没有、机器上还留着的应用服务：列出来、能清。见 app_orphan.go
	mux.HandleFunc("GET /api/apps/orphans", apiAuth(adminOnly(apiAppOrphans)))
	mux.HandleFunc("POST /api/apps/orphans/purge", apiAuth(adminOnly(apiAppOrphansPurge)))
	mux.HandleFunc("POST /api/apps", apiAuth(adminOnly(apiAppCreate)))
	mux.HandleFunc("POST /api/apps/{id}/update", apiAuth(adminOnly(apiAppUpdate)))
	mux.HandleFunc("POST /api/apps/{id}/delete", apiAuth(adminOnly(apiAppDelete)))
	mux.HandleFunc("POST /api/apps/{id}/republish", apiAuth(adminOnly(apiAppRepublish)))
	mux.HandleFunc("GET /api/apps/{id}/service", apiAuth(adminOnly(apiAppServiceState)))
	mux.HandleFunc("POST /api/apps/{id}/service/{action}", apiAuth(adminOnly(apiAppServiceAction)))
	mux.HandleFunc("GET /api/apps/{id}/service/logs", apiAuth(adminOnly(apiAppServiceLogs)))
	mux.HandleFunc("GET /api/apps/{id}/health", apiAuth(adminOnly(apiAppHealth)))
	// 交付清单：能不能交给别人用（七项只读检查）。见 app_deliver.go
	mux.HandleFunc("GET /api/apps/{id}/deliver", apiAuth(adminOnly(apiAppDeliver)))
	mux.HandleFunc("GET /api/apps/{id}/db", apiAuth(adminOnly(apiAppDbEnv)))
	mux.HandleFunc("POST /api/apps/{id}/db/rewrite", apiAuth(adminOnly(apiAppDbRewrite)))
	mux.HandleFunc("GET /api/php/versions", apiAuth(adminOnly(apiPHPVersions)))
	// PHP 设置页：读/改 php.ini 和进程池。改系统文件的活，只给管理员
	mux.HandleFunc("GET /api/php/settings", apiAuth(adminOnly(apiPHPSettings)))
	mux.HandleFunc("POST /api/php/settings", apiAuth(adminOnly(apiPHPSettingsSave)))
	// 模拟一台机器：只算不回写。买机/迁机前先看看"32 核 64G 会配成什么样"
	mux.HandleFunc("POST /api/capacity/preview", apiAuth(adminOnly(apiCapacityPreview)))
	// 数据库容量：账上给多少 vs 实际跑着多少；写进配置；重启让它生效（重启要人点）
	mux.HandleFunc("GET /api/capacity/db", apiAuth(adminOnly(apiDBCapacityStatus)))
	mux.HandleFunc("POST /api/capacity/db/apply", apiAuth(adminOnly(apiDBCapacityApply)))
	mux.HandleFunc("POST /api/capacity/db/restart", apiAuth(adminOnly(apiDBCapacityRestart)))
	mux.HandleFunc("GET /api/php/extensions", apiAuth(adminOnly(apiPHPExtList)))
	mux.HandleFunc("POST /api/php/extensions", apiAuth(adminOnly(apiPHPExtInstall)))
	// 装一个新 PHP 版本：装系统包，只给管理员，并且受系统操作闸门管
	mux.HandleFunc("GET /api/php/install", apiAuth(adminOnly(apiPHPInstallGet)))
	mux.HandleFunc("POST /api/php/install", apiAuth(adminOnly(apiPHPInstallStart)))
	mux.HandleFunc("GET /api/sites", apiAuth(anyRole(apiSitesList)))
	mux.HandleFunc("POST /api/sites", apiAuth(adminOnly(apiSitesAdd)))
	// 粘贴网页建站：粘一整页 HTML，建站和上线一步做完
	mux.HandleFunc("POST /api/sites/paste", apiAuth(adminOnly(apiSitesPaste)))
	// 存量站一键改独立运行：真活（useradd、写池、reload php-fpm、改属主、重发配置）
	// 要几十秒，丢后台任务跑，接口只占坑。进度与结果走下面那个 GET。
	mux.HandleFunc("POST /api/sites/isolate-all", apiAuth(adminOnly(apiSitesIsolateAll)))
	mux.HandleFunc("GET /api/sites/isolate-all/job", apiAuth(adminOnly(apiSitesIsolateAllJob)))
	// 把 PHP 从网页服务器身份里拆出来（只做一次，机器级）：建 sw_shared、换共享池、
	// 把共用身份那些站的文件属主交给它。慢活在后台，接口只占坑。
	mux.HandleFunc("POST /api/sites/shared-identity", apiAuth(adminOnly(apiSitesSharedIdentity)))
	mux.HandleFunc("GET /api/sites/shared-identity/job", apiAuth(adminOnly(apiSitesSharedIdentityJob)))
	mux.HandleFunc("DELETE /api/sites/{id}", apiAuth(adminOnly(apiSitesDelete)))
	mux.HandleFunc("PUT /api/sites/{id}", apiAuth(adminOnly(apiSitesUpdate)))
	mux.HandleFunc("GET /api/sites/{id}/upstream", apiAuth(adminOnly(apiSiteUpstream)))
	mux.HandleFunc("POST /api/sites/{id}/cdn-mode", apiAuth(adminOnly(apiSiteCdnMode)))
	mux.HandleFunc("POST /api/sites/{id}/toggle", apiAuth(anyRole(apiSitesToggle)))
	// 台账有、目录没了：补一个空壳目录（只建壳，不动已有文件）
	mux.HandleFunc("POST /api/sites/{id}/repair-dir", apiAuth(adminOnly(apiSiteRepairDir)))
	mux.HandleFunc("POST /api/sites/{id}/wordpress", apiAuth(adminOnly(apiWordPressDeploy)))
	mux.HandleFunc("GET /api/sites/{id}/wordpress", apiAuth(adminOnly(apiWordPressStatus)))
	// 站点体检：装完当场查一遍，修好之后回来再查一遍
	mux.HandleFunc("GET /api/sites/{id}/health", apiAuth(adminOnly(apiSiteHealth)))
	// 排障问诊：站打不开时，把该看的看一遍，用人话给结论（不联网、不调模型）
	mux.HandleFunc("GET /api/sites/{id}/diagnose", apiAuth(adminOnly(apiSiteDiagnose)))
	// 把问诊结果交给配好的 AI 再讲一遍大白话（没配 AI 时这个接口只回提示）
	mux.HandleFunc("POST /api/sites/{id}/diagnose/explain", apiAuth(adminOnly(apiDiagnoseExplain)))
	mux.HandleFunc("POST /api/sites/{id}/health/fix", apiAuth(adminOnly(apiSiteHealthFix)))

	// API - 客户层：客户档案、站点绑客户、续费登记、到期快筛
	mux.HandleFunc("GET /api/customers", apiAuth(adminOnly(apiCustomersList)))
	mux.HandleFunc("POST /api/customers", apiAuth(adminOnly(apiCustomersCreate)))
	mux.HandleFunc("PUT /api/customers/{id}", apiAuth(adminOnly(apiCustomersUpdate)))
	mux.HandleFunc("DELETE /api/customers/{id}", apiAuth(adminOnly(apiCustomersDelete)))
	mux.HandleFunc("POST /api/sites/{id}/customer", apiAuth(adminOnly(apiSiteCustomerBind)))
	mux.HandleFunc("POST /api/sites/{id}/renew", apiAuth(adminOnly(apiSiteRenew)))
	mux.HandleFunc("GET /api/expiring", apiAuth(anyRole(apiExpiring)))
	mux.HandleFunc("GET /api/my/renewals", apiAuth(anyRole(apiMyRenewals)))
	mux.HandleFunc("GET /api/my/notices", apiAuth(anyRole(apiMyNotices)))
	mux.HandleFunc("GET /api/notices", apiAuth(adminOnly(apiNoticesList)))
	mux.HandleFunc("POST /api/notices", apiAuth(adminOnly(apiNoticesCreate)))
	mux.HandleFunc("PUT /api/notices/{id}", apiAuth(adminOnly(apiNoticesUpdate)))
	mux.HandleFunc("DELETE /api/notices/{id}", apiAuth(adminOnly(apiNoticesDelete)))

	// API - AI 整站部署（第一段：读规则 + 上传预检）
	// 不走 adminOnly：部署令牌被包装成管理员会话，真正的边界在 apiAuth 的
	// 部署令牌分支和 handler 里的站点归属核对。
	mux.HandleFunc("GET /api/sites/{id}/ai/rules", apiAuth(apiAIRules))
	mux.HandleFunc("POST /api/sites/{id}/ai/checks", apiAuth(apiAICheck))
	// 第二段：申请发布、查进度、确认、取消、回滚、版本列表、站点开关。
	// 确认和回滚只能管理员本人点，handler 里用 aiIsAdminHuman 判定——
	// 既要是登录进来的人（不是令牌，部署令牌会被包装成管理员会话），
	// 角色还得确实是管理员（站点管理员登录同样没有令牌，光看「不是令牌」会放错人）。
	mux.HandleFunc("POST /api/sites/{id}/ai/deployments", apiAuth(apiAIDeployCreate))
	mux.HandleFunc("GET /api/sites/{id}/ai/deployments", apiAuth(apiAIDeployList))
	mux.HandleFunc("GET /api/sites/{id}/ai/deployments/{deployment_id}", apiAuth(apiAIDeployGet))
	mux.HandleFunc("POST /api/sites/{id}/ai/deployments/{deployment_id}/confirm", apiAuth(apiAIDeployConfirm))
	mux.HandleFunc("POST /api/sites/{id}/ai/deployments/{deployment_id}/cancel", apiAuth(apiAIDeployCancel))
	mux.HandleFunc("POST /api/sites/{id}/ai/deployments/{deployment_id}/rollback", apiAuth(apiAIDeployRollback))
	// 回滚是按“备份版本”来的，跟具体哪条部署单没关系，所以另给一条干净的路。
	mux.HandleFunc("POST /api/sites/{id}/ai/rollback", apiAuth(apiAIDeployRollback))
	mux.HandleFunc("GET /api/sites/{id}/ai/rollbacks", apiAuth(apiAIRollbackVersions))
	mux.HandleFunc("GET /api/sites/{id}/ai/settings", apiAuth(adminOnly(apiAISettingsGet)))
	mux.HandleFunc("POST /api/sites/{id}/ai/settings", apiAuth(adminOnly(apiAISettingsSet)))

	// API - 数据库
	mux.HandleFunc("GET /api/databases", apiAuth(adminOnly(apiDatabasesList)))
	mux.HandleFunc("POST /api/databases", apiAuth(adminOnly(apiDatabasesCreate)))
	mux.HandleFunc("PUT /api/databases/{id}", apiAuth(adminOnly(apiDatabasesUpdate)))
	mux.HandleFunc("DELETE /api/databases/{id}", apiAuth(adminOnly(apiDatabasesDelete)))
	mux.HandleFunc("POST /api/databases/{id}/password", apiAuth(adminOnly(apiDatabasesPassword)))
	// 外部数据库：只登记、只连测。建/删/备份一概不给——那是人家的库。
	mux.HandleFunc("POST /api/databases/external", apiAuth(adminOnly(apiDatabasesExternalCreate)))
	mux.HandleFunc("POST /api/databases/{id}/test", apiAuth(adminOnly(apiDatabasesExternalTest)))
	// 手动导出：先看有哪些表、再挑表导一份 SQL（落面板备份目录或指定目录）
	mux.HandleFunc("GET /api/databases/{id}/tables", apiAuth(adminOnly(apiDBTables)))
	mux.HandleFunc("POST /api/databases/{id}/export", apiAuth(adminOnly(apiDBExport)))
	// 「删掉的库」：删之前自动留的备份，30 天内能捞回来。高危，只给管理员。
	mux.HandleFunc("GET /api/db-trash", apiAuth(adminOnly(apiDbTrashList)))
	mux.HandleFunc("POST /api/db-trash/{id}/restore", apiAuth(adminOnly(apiDbTrashRestore)))
	mux.HandleFunc("DELETE /api/db-trash/{id}", apiAuth(adminOnly(apiDbTrashPurge)))

	// 数据库定时备份：面板自己按分钟盯，到点 dump 一份，按保留份数删老的。
	mux.HandleFunc("GET /api/db-backups", apiAuth(adminOnly(apiDBBackupsList)))
	mux.HandleFunc("POST /api/db-backups", apiAuth(adminOnly(apiDBBackupsSave)))
	mux.HandleFunc("POST /api/db-backups/{id}", apiAuth(adminOnly(apiDBBackupsSave)))
	mux.HandleFunc("DELETE /api/db-backups/{id}", apiAuth(adminOnly(apiDBBackupsDelete)))
	mux.HandleFunc("POST /api/db-backups/{id}/run", apiAuth(adminOnly(apiDBBackupsRun)))
	mux.HandleFunc("GET /api/db-backups/{id}/files", apiAuth(adminOnly(apiDBBackupsFiles)))

	// API - 文件
	mux.HandleFunc("GET /api/files", apiAuth(filesGate(apiFilesList)))
	mux.HandleFunc("GET /api/files/read", apiAuth(filesGate(apiFilesRead)))
	mux.HandleFunc("POST /api/files/write", apiAuth(filesGate(apiFilesWrite)))
	mux.HandleFunc("POST /api/files/mkdir", apiAuth(filesGate(apiFilesMkdir)))
	mux.HandleFunc("POST /api/files/mkfile", apiAuth(filesGate(apiFilesMkfile)))
	mux.HandleFunc("POST /api/files/delete", apiAuth(filesGate(apiFilesDelete)))
	mux.HandleFunc("POST /api/files/rename", apiAuth(filesGate(apiFilesRename)))
	mux.HandleFunc("POST /api/files/upload", apiAuth(filesGate(apiFilesUpload)))
	mux.HandleFunc("POST /api/files/unzip", apiAuth(filesGate(apiFilesUnzip)))
	mux.HandleFunc("POST /api/files/lift", apiAuth(filesGate(apiFilesLift)))
	mux.HandleFunc("GET /api/files/download", apiAuth(filesGate(apiFilesDownload)))

	// API - 回收站
	mux.HandleFunc("GET /api/trash", apiAuth(adminOnly(apiTrashList)))
	mux.HandleFunc("POST /api/trash/empty", apiAuth(adminOnly(apiTrashEmpty)))
	mux.HandleFunc("POST /api/trash/orphans/purge", apiAuth(adminOnly(apiTrashPurgeOrphans)))
	mux.HandleFunc("POST /api/trash/{id}/restore", apiAuth(adminOnly(apiTrashRestore)))
	mux.HandleFunc("POST /api/trash/{id}/purge", apiAuth(adminOnly(apiTrashPurge)))

	// API - 文件备份
	mux.HandleFunc("GET /api/backups", apiAuth(adminOnly(apiBackupList)))
	mux.HandleFunc("POST /api/backups", apiAuth(adminOnly(apiBackupCreate)))
	mux.HandleFunc("GET /api/backups/status", apiAuth(adminOnly(apiBackupStatus)))
	mux.HandleFunc("GET /api/backup/options", apiAuth(adminOnly(apiBackupOptions)))
	mux.HandleFunc("POST /api/backups/import/upload", apiAuth(adminOnly(apiBackupImportUpload)))
	mux.HandleFunc("POST /api/backups/import/run", apiAuth(adminOnly(apiBackupImportRun)))
	mux.HandleFunc("GET /api/backups/download/{id}", apiAuth(adminOnly(apiBackupDownload)))
	mux.HandleFunc("GET /api/backups/export", apiAuth(adminOnly(apiBackupExport)))
	mux.HandleFunc("POST /api/backups/{id}/restore", apiAuth(adminOnly(apiBackupRestore)))
	mux.HandleFunc("POST /api/backups/{id}/check", apiAuth(adminOnly(apiBackupCheck)))
	mux.HandleFunc("POST /api/backups/cleanup", apiAuth(adminOnly(apiBackupCleanup)))
	// 备份加密：看状态、要迁移码、导迁移码、开关。迁移码=钥匙本体，都要再验一遍密码
	mux.HandleFunc("GET /api/backups/encryption", apiAuth(adminOnly(apiBackupEncryptionState)))
	mux.HandleFunc("POST /api/backups/encryption/code", apiAuth(adminOnly(apiBackupEncryptionCode)))
	mux.HandleFunc("POST /api/backups/encryption/import", apiAuth(adminOnly(apiBackupEncryptionImport)))
	mux.HandleFunc("POST /api/backups/encryption/toggle", apiAuth(adminOnly(apiBackupEncryptionToggle)))
	mux.HandleFunc("GET /api/backups/encryption/check", apiAuth(adminOnly(apiBackupEncryptionCheck)))
	mux.HandleFunc("DELETE /api/backups/{id}", apiAuth(adminOnly(apiBackupDelete)))
	// 备份存到别处（另一块盘 / 另一台服务器）
	mux.HandleFunc("GET /api/backup/mirror", apiAuth(adminOnly(apiBackupMirrorGet)))
	mux.HandleFunc("POST /api/backup/mirror", apiAuth(adminOnly(apiBackupMirrorSave)))
	mux.HandleFunc("POST /api/backup/mirror/test", apiAuth(adminOnly(apiBackupMirrorTest)))
	mux.HandleFunc("POST /api/backup/mirror/push", apiAuth(adminOnly(apiBackupMirrorPush)))
	mux.HandleFunc("GET /api/backup/mirror/s3/files", apiAuth(adminOnly(apiMirrorS3Files)))
	mux.HandleFunc("POST /api/backup/mirror/s3/pull", apiAuth(adminOnly(apiMirrorS3Pull)))
	// 存储占用总览：四处备份各占多少、盘还剩多少、按上限清一次
	mux.HandleFunc("GET /api/storage", apiAuth(adminOnly(apiStorageGet)))
	mux.HandleFunc("POST /api/storage/cap", apiAuth(adminOnly(apiStorageCapSave)))
	mux.HandleFunc("POST /api/storage/clean", apiAuth(adminOnly(apiStorageClean)))
	// 排障：谁把全局锁占久了（只留最近一批，重启清空）
	mux.HandleFunc("GET /api/diag/lock", apiAuth(adminOnly(apiLockStats)))
	// 网站里能放多大：按机器档位卡图片/音频，视频一律不收
	// 限额只读：站点管理员的文件页也要把"这一档收多大"写在页面上，所以放宽到登录即可
	mux.HandleFunc("GET /api/upload/limits", apiAuth(anyRole(apiUploadLimitsGet)))
	mux.HandleFunc("POST /api/upload/limits", apiAuth(adminOnly(apiUploadLimitsSave)))
	mux.HandleFunc("GET /api/traffic/summary", apiAuth(adminOnly(apiTrafficSummary)))

	// API - 诊断包
	mux.HandleFunc("GET /api/diagnose", apiAuth(adminOnly(apiDiagnoseList)))
	mux.HandleFunc("POST /api/diagnose", apiAuth(adminOnly(apiDiagnoseCreate)))
	mux.HandleFunc("GET /api/diagnose/job", apiAuth(adminOnly(apiDiagnoseJob)))
	mux.HandleFunc("GET /api/diagnose/download/{id}", apiAuth(adminOnly(apiDiagnoseDownload)))
	mux.HandleFunc("DELETE /api/diagnose/{id}", apiAuth(adminOnly(apiDiagnoseDelete)))

	// API - 计划任务
	mux.HandleFunc("GET /api/cron", apiAuth(adminOnly(apiCronList)))
	mux.HandleFunc("POST /api/cron", apiAuth(adminOnly(apiCronAdd)))
	mux.HandleFunc("DELETE /api/cron/{id}", apiAuth(adminOnly(apiCronDelete)))
	mux.HandleFunc("POST /api/cron/{id}/toggle", apiAuth(adminOnly(apiCronToggle)))
	mux.HandleFunc("POST /api/cron/{id}/run", apiAuth(adminOnly(apiCronRun)))
	mux.HandleFunc("GET /api/cron/orphans", apiAuth(adminOnly(apiCronOrphans)))
	mux.HandleFunc("POST /api/cron/orphans/purge", apiAuth(adminOnly(apiCronOrphansPurge)))

	// API - 防火墙
	mux.HandleFunc("GET /api/firewall", apiAuth(adminOnly(apiFirewallList)))
	mux.HandleFunc("GET /api/firewall/status", apiAuth(adminOnly(apiFirewallStatus)))
	mux.HandleFunc("GET /api/firewall/verify", apiAuth(adminOnly(apiFirewallVerify)))
	mux.HandleFunc("GET /api/firewall/persist", apiAuth(adminOnly(apiFirewallPersistGet)))
	mux.HandleFunc("POST /api/firewall/persist", apiAuth(adminOnly(apiFirewallPersistSet)))
	mux.HandleFunc("POST /api/firewall", apiAuth(adminOnly(apiFirewallAdd)))
	mux.HandleFunc("POST /api/firewall/{id}/apply", apiAuth(adminOnly(apiFirewallApply)))
	mux.HandleFunc("POST /api/firewall/{id}/revoke", apiAuth(adminOnly(apiFirewallRevoke)))
	mux.HandleFunc("DELETE /api/firewall/{id}", apiAuth(adminOnly(apiFirewallDelete)))

	// API - SSL
	mux.HandleFunc("GET /api/ssl", apiAuth(anyRole(apiSSLList)))
	mux.HandleFunc("POST /api/ssl", apiAuth(adminOnly(apiSSLAdd)))
	mux.HandleFunc("DELETE /api/ssl/{id}", apiAuth(adminOnly(apiSSLDelete)))
	mux.HandleFunc("POST /api/ssl/apply", apiAuth(adminOnly(apiSSLApply)))
	mux.HandleFunc("POST /api/ssl/dns/start", apiAuth(adminOnly(apiSSLApplyDNS)))
	mux.HandleFunc("POST /api/ssl/dns/finish", apiAuth(adminOnly(apiSSLApplyDNSFinish)))
	mux.HandleFunc("GET /api/ssl/dns/check", apiAuth(adminOnly(apiSSLDNSCheck)))
	mux.HandleFunc("GET /api/ssl/status", apiAuth(anyRole(apiSSLStatus)))
	// 申请证书时的域名候选池：把 nginx 里写着、DNS 又真指向本机的域名捞出来，
	// 省得用户对着一串空下拉框自己敲。只读，管理员才看得到站点归属。
	mux.HandleFunc("GET /api/ssl/domains", apiAuth(adminOnly(apiSSLDomains)))
	// 重装/换数据目录后，系统 nginx 里可能躺着上一版的站点配置（sanyi-*.conf）。
	// 它们是"建什么都建不了"的常见原因，得能查出来、能一键停用。
	mux.HandleFunc("GET /api/sites/orphans", apiAuth(adminOnly(apiSiteOrphans)))
	mux.HandleFunc("POST /api/sites/orphans/disable", apiAuth(adminOnly(apiSiteOrphansDisable)))
	mux.HandleFunc("GET /api/sites/orphans/dirs", apiAuth(adminOnly(apiSiteOrphanDirs)))
	mux.HandleFunc("POST /api/sites/orphans/dirs/purge", apiAuth(adminOnly(apiSiteOrphanDirsPurge)))
	mux.HandleFunc("GET /api/sites/orphans/isolation", apiAuth(adminOnly(apiSiteOrphanIsolation)))
	mux.HandleFunc("POST /api/sites/orphans/isolation/purge", apiAuth(adminOnly(apiSiteOrphanIsolationPurge)))
	mux.HandleFunc("POST /api/ssl/{id}/renew", apiAuth(anyRole(apiSSLRenew)))
	mux.HandleFunc("POST /api/ssl/{id}/sync-names", apiAuth(adminOnly(apiSSLSyncNames)))

	// 一条龙建站：域名解析过来以后，建站+签证书+地址归一一次做完。
	// 每项都能"先不做"，所以它不是"一个大按钮"，而是带确认清单的向导。
	mux.HandleFunc("GET /api/onboard/check", apiAuth(adminOnly(apiOnboardCheck)))
	mux.HandleFunc("POST /api/onboard/run", apiAuth(adminOnly(apiOnboardRun)))
	mux.HandleFunc("POST /api/onboard/repair", apiAuth(adminOnly(apiOnboardRepair)))
	mux.HandleFunc("GET /api/onboard/status", apiAuth(anyRole(apiOnboardStatus)))

	// API - Docker
	mux.HandleFunc("GET /api/docker", apiAuth(adminOnly(apiDockerList)))
	mux.HandleFunc("POST /api/docker/install", apiAuth(adminOnly(apiDockerInstall)))
	mux.HandleFunc("POST /api/docker/daemon", apiAuth(adminOnly(apiDockerDaemon)))
	mux.HandleFunc("POST /api/docker/{cid}/{action}", apiAuth(adminOnly(apiDockerCtl)))
	mux.HandleFunc("GET /api/docker/job", apiAuth(adminOnly(apiDockerJob)))

	// API - 应用商店
	mux.HandleFunc("GET /api/market/components", apiAuth(adminOnly(apiMarketComponents)))
	// 装软件改成后台跑了，这个接口给页面轮询进度用（装到哪一步、成没成）
	mux.HandleFunc("GET /api/market/job", apiAuth(adminOnly(apiMarketJob)))
	// 装 PHP 扩展也是后台跑，这个接口给页面轮询进度
	mux.HandleFunc("GET /api/php/extensions/job", apiAuth(adminOnly(apiPHPExtJob)))
	mux.HandleFunc("POST /api/market/install", apiAuth(adminOnly(apiMarketInstall)))
	mux.HandleFunc("POST /api/market/wordpress", apiAuth(adminOnly(apiMarketWordpress)))

	// API - 设置
	mux.HandleFunc("GET /api/settings", apiAuth(anyRole(apiSettingsGet)))
	// AI 接入口：一套设置（地址+钥匙+模型名）三种用法，不填也不影响别的功能
	mux.HandleFunc("GET /api/assistant/settings", apiAuth(adminOnly(apiAssistantGet)))
	mux.HandleFunc("POST /api/assistant/settings", apiAuth(adminOnly(apiAssistantSave)))
	mux.HandleFunc("POST /api/assistant/test", apiAuth(adminOnly(apiAssistantTest)))
	// 面板内 AI 对话：能自由打字，模型自己点只读工具去查（见 aichat.go）
	mux.HandleFunc("POST /api/ai/chat", apiAuth(adminOnly(apiAIChat)))
	mux.HandleFunc("POST /api/settings/panel", apiAuth(adminOnly(apiSettingsPanel)))
	mux.HandleFunc("POST /api/settings/password", apiAuth(anyRole(apiSettingsPassword)))
	mux.HandleFunc("GET /api/settings/logs", apiAuth(adminOnly(apiSettingsLogs)))
	// nginx 旧配置备份：列一下、整批收拾（挪进子目录，不删）
	mux.HandleFunc("GET /api/settings/nginx-oldconfs", apiAuth(adminOnly(apiNginxOldConfsList)))
	mux.HandleFunc("POST /api/settings/nginx-oldconfs/clean", apiAuth(adminOnly(apiNginxOldConfsClean)))
	// 系统操作保护：档位 + 这台机器上不归面板管的站和库
	mux.HandleFunc("GET /api/guard/status", apiAuth(adminOnly(apiGuardStatus)))
	// 对外 API 令牌（只有登录着的管理员能管，令牌自己进不来）
	mux.HandleFunc("GET /api/tokens", apiAuth(adminOnly(apiTokensList)))
	mux.HandleFunc("POST /api/tokens", apiAuth(adminOnly(apiTokensCreate)))
	mux.HandleFunc("POST /api/tokens/{id}/revoke", apiAuth(adminOnly(apiTokensRevoke)))
	mux.HandleFunc("DELETE /api/tokens/{id}", apiAuth(adminOnly(apiTokensDelete)))
	// 令牌调用账：逐条明细 + 按天/按租户汇总，都只在面板上给人看
	mux.HandleFunc("GET /api/audit", apiAuth(adminOnly(apiAuditList)))
	mux.HandleFunc("GET /api/tokens/usage", apiAuth(adminOnly(apiTokenUsage)))
	// /api/ 底下的漏网请求兜一句人话。
	// 以前路径写错（比如把 /api/system/overview 写成 /api/system/disk）
	// 会掉进页面兜底，给客户端回一个 302 跳登录页——对方只会以为是钥匙失效，
	// 其实是接口名写错了，翻半天翻不出来。
	// 具体路由都比这个模式更具体，Go 1.22 的多路复用器会先命中它们。
	apiNotFound := func(w http.ResponseWriter, r *http.Request) {
		errJSON(w, http.StatusNotFound, codeNotFound,
			"没这个接口："+r.URL.Path+"。清单见 /api/v1/openapi.json，或翻面板里的《对外API说明》")
	}
	// 必须按方法逐个注册：不带方法的 "/api/" 跟页面兜底的 "GET /"
	// 在 Go 1.22 的多路复用器里判不出谁优先，启动就 panic。
	for _, m := range []string{"GET ", "POST ", "PUT ", "PATCH ", "DELETE "} {
		mux.HandleFunc(m+"/api/", apiNotFound)
	}
	mux.HandleFunc("GET /api/settings/https", apiAuth(adminOnly(apiPanelHTTPSStatus)))
	mux.HandleFunc("GET /api/security/check", apiAuth(adminOnly(apiSecurityCheck)))
	mux.HandleFunc("POST /api/settings/https/enable", apiAuth(adminOnly(apiPanelHTTPSEnable)))
	mux.HandleFunc("POST /api/settings/https/disable", apiAuth(adminOnly(apiPanelHTTPSDisable)))

	// API - 账号（管理员专属）
	// 自己的额度与用量：站点管理员、客户后台都要显示「还能放多少」。
	mux.HandleFunc("GET /api/quota", apiAuth(anyRole(apiQuotaMine)))
	mux.HandleFunc("GET /api/users", apiAuth(adminOnly(apiUsersList)))
	mux.HandleFunc("POST /api/users", apiAuth(adminOnly(apiUsersAdd)))
	mux.HandleFunc("PUT /api/users/{id}", apiAuth(adminOnly(apiUsersUpdate)))
	mux.HandleFunc("DELETE /api/users/{id}", apiAuth(adminOnly(apiUsersDelete)))
	mux.HandleFunc("POST /api/settings/multi_user", apiAuth(adminOnly(apiMultiUserToggle)))

	// 网站日志：只读。日志里带访客 IP 和请求地址，先只给管理员
	mux.HandleFunc("GET /api/logs", apiAuth(adminOnly(apiLogFiles)))
	mux.HandleFunc("GET /api/logs/read", apiAuth(adminOnly(apiLogRead)))
	mux.HandleFunc("GET /api/logs/download", apiAuth(adminOnly(apiLogDownload)))

	// 使用说明（给 AI）：不带参数给目录，带 topic 给那一节原文，带 q 搜关键词
	mux.HandleFunc("GET /api/help", apiAuth(adminOnly(apiHelp)))

	// 静态资源
	// 升级面板时 css/js 的文件名不变，浏览器要是死抱着旧缓存不放，界面就会花。
	// 这里让浏览器每次都回服务器问一句"变了吗"：没变回 304，几乎不耗流量。
	staticFS := http.StripPrefix("/static/", http.FileServer(http.Dir(StaticDir)))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		staticFS.ServeHTTP(w, r)
	})
	// 使用说明里的截图：跟说明书一起编在二进制里，不靠 web 目录，
	// 所以换机器、只换程序都不会看到一排裂图。
	// 有些浏览器（尤其直接打开接口地址、老内核、收藏栏）不看页面里的 <link rel="icon">，
	// 上来就请求 /favicon.ico。以前这里回 404，白记一条错；现在直接给同一个 svg。
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, filepath.Join(StaticDir, "img", "logo.svg"))
	})
	mux.HandleFunc("GET /static/help/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.StripPrefix("/static/help/", http.FileServer(http.FS(helpShots))).ServeHTTP(w, r)
	})

	// 404
	mux.HandleFunc("/", handle404)

	return mux
}

// buildHandler 组装最终对外 Handler：
// 安全头 → 错误记账 → panic 兜底 → 全局数据锁 → 路由。
//
// 记账必须夹在 panic 兜底外面：里面那层已经把 panic 变成 500 了，
// 外面这层只看最终状态码，不用再操心并发和崩溃。
func buildHandler() http.Handler {
	// 顺序有讲究：apiVersionAlias 必须在 storeGuard 外面。里面的锁策略、
	// 只读拦截、路径豁免全是按 "/api/xxx" 判的，改写晚一步就全落空。
	// jsonBodyGuard 排在 storeGuard 外面：坏请求不必先抢全局锁再被拒。
	return gzipText(securityHeaders(recordErrors(recoverPanic(apiVersionAlias(jsonBodyGuard(storeGuard(newServer())))))))
}

// apiVersionAlias 让 /api/v1/xxx 走 /api/xxx 那一套。
//
// 为什么用改写而不是把每条路由再注册一遍：注册两遍等于开两个入口各自演化，
// 迟早出现"v1 能用、老路径不能"这种分裂；改写只有一处，永远同一套逻辑、
// 同一套权限判断、同一套错误码。查询串原样带过去。
//
// openapi.json 单独放过：它是这个前缀下唯一一个"新东西"，没有老路径对应。
func apiVersionAlias(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/api/v1"
		if r.URL.Path == prefix+"/openapi.json" || !strings.HasPrefix(r.URL.Path, prefix+"/") {
			next.ServeHTTP(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/api" + strings.TrimPrefix(r.URL.Path, prefix)
		r2.RequestURI = r2.URL.Path
		if r.URL.RawQuery != "" {
			r2.RequestURI += "?" + r.URL.RawQuery
		}
		next.ServeHTTP(w, r2)
	})
}
