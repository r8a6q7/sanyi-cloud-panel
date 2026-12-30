/* =========================================================================
   三亿控云 - 公共工具库
   API 封装、弹窗、提示、通用表单处理
   ========================================================================= */

window.Sanyi = {
  // 统一的 API 请求封装
  // extra 可以带额外请求头（重发确认用）；后台回 code=2 表示"这一步要动系统，先问一句"，
  // 弹确认后再带着 X-Sanyi-Confirm 头重发一次。
  async api(url, method = "GET", body = null, extra = null) {
    const opts = { method, headers: Object.assign({}, extra || {}) };
    if (body && !(body instanceof FormData)) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    } else if (body instanceof FormData) {
      opts.body = body;
    }
    let res;
    try {
      res = await fetch(url, opts);
    } catch (e) {
      throw new Error("连不上服务器，检查一下网络，或刷新页面重试");
    }
    if (res.status === 401) {
      location.href = "/login";
      throw new Error("登录已过期，请重新登录");
    }
    let data;
    try {
      data = await res.json();
    } catch (e) {
      throw new Error("服务器返回的内容看不懂，可能是面板出问题了，看下日志");
    }
    if (data.code === 2) {
      // 已经带着确认头重发过一次，后端还要确认：说明它根本不认这个头，
      // 再往下递归就是无限弹窗，这个问题得让人看见，不能一直转圈。
      if ((extra || {})["X-Sanyi-Confirm"]) {
        throw new Error("系统还是要求再确认一次，说明服务端没认这次的确认。刷新页面重试；还不行就看下系统操作保护是不是设成了「每次都问」");
      }
      // 系统操作保护：改前确认档位。说清要动什么，点了头才发出去。
      const ok = await Sanyi.confirmDialog({
        title: "这一步会动系统",
        message: Sanyi.esc(data.msg || "这个操作会改系统里的东西，确定继续？"),
        danger: false,
        okText: "确认，动手",
        cancelText: "算了",
      });
      if (!ok) throw new Error("已取消");
      return Sanyi.api(url, method, body, Object.assign({}, extra || {}, { "X-Sanyi-Confirm": "1" }));
    }
    if (data.code !== 0) throw new Error(Sanyi.friendly(data.msg || "请求失败"));
    return data.data;
  },

  // 把后台的技术化报错翻译成“人话 + 下一步”
  friendly(msg) {
    const map = [
      ["无权访问", "这个位置打不开：要么不在网站目录里，要么是个快捷方式。换成网站里面的文件再试"],
      ["不能为空", "名字没填，随便起个英文名就行"],
      ["名称不合法", "名字只能用英文字母、数字、横线或下划线，别用中文和 / 这类符号"],
      ["文件过大（超过 20MB）", "这个文件太大了，没法直接在网页里编辑。请用「下载」或者去服务器上看"],
      ["用户名或密码错误", "账号或密码不对，检查一下再输入"],
      ["登录失败次数过多", "输错太多次了，等几分钟再试"],
      ["原密码错误", "原来的密码填错了，再核对一次"],
      ["任务不存在", "这个任务好像已经被删掉了，刷新页面看看"],
      ["文件不存在", "这个文件不在了，刷新页面看看"],
      ["请求失败", "出了点小问题，刷新页面再试一次"],
      ["未登录", "登录已过期，请重新登录"],
    ];
    for (const [k, v] of map) {
      if (msg && msg.indexOf(k) !== -1) return v;
    }
    return msg;
  },

  // 提示
  // type 是 error 的时候，顺手在右边挂一个「复制反馈」：
  // 用户遇到错，点一下就能把版本、系统和这次错误一起复制走，
  // 不用再让他描述"我是点了哪里然后怎么怎么样"。
  toast(msg, type = "success") {
    let box = document.getElementById("toast-box");
    if (!box) {
      box = document.createElement("div");
      box.id = "toast-box";
      document.body.appendChild(box);
    }
    const t = document.createElement("div");
    t.className = `toast ${type}`;
    const span = document.createElement("span");
    span.textContent = msg;
    t.appendChild(span);
    if (type === "error") {
      const act = document.createElement("button");
      act.type = "button";
      act.className = "toast-act";
      act.textContent = "复制反馈";
      act.onclick = (ev) => {
        ev.stopPropagation();
        Sanyi.copyFeedback(location.pathname, msg);
      };
      t.appendChild(act);
    }
    box.appendChild(t);
    // 出错的提示多留一会儿，给人时间点那个按钮。
    const life = type === "error" ? 8000 : 2800;
    setTimeout(() => {
      t.style.opacity = "0";
      t.style.transition = "opacity .3s";
      setTimeout(() => t.remove(), 300);
    }, life);
  },

  // 复制反馈信息：向后台要一段已经打好码的话，塞进剪贴板。
  // 后台拿不到对应的错误记录也没关系，会给环境信息加一句提示，照样能用。
  async copyFeedback(path = "", msg = "") {
    const q = new URLSearchParams();
    if (path) q.set("path", path);
    if (msg) q.set("msg", msg);
    let text = "";
    try {
      const res = await fetch("/api/feedback/text?" + q.toString(), {
        headers: { Accept: "application/json" },
      });
      if (res.status === 401) {
        Sanyi.toast("登录过期了，重新登录后再点一次", "error");
        return;
      }
      const d = await res.json();
      text = (d && d.data && d.data.text) || "";
      if (!text) throw new Error("后台没给内容");
    } catch (e) {
      Sanyi.toast("没拿到反馈信息：" + (e.message || "网络不通"), "error");
      return;
    }
    try {
      await Sanyi.writeClipboard(text);
      Sanyi.toast("反馈信息复制好了，粘到微信发过去就行");
    } catch (e) {
      // 自动复制被浏览器拦了（http 下常见）。别把人卡这儿：
      // 把原文摊出来，让他手动全选，效果一样。
      Sanyi.showCopyFallback(text);
    }
  },

  // 手动兜底：弹一个只读框，已经全选好，按 Ctrl+C 就走。
  showCopyFallback(text) {
    const old = document.getElementById("copy-fallback");
    if (old) old.remove();
    const wrap = document.createElement("div");
    wrap.id = "copy-fallback";
    wrap.className = "copy-fallback";
    wrap.innerHTML =
      '<div class="cf-box">' +
      '<div class="cf-head">浏览器没让自动复制，框里的字已经全选，按 Ctrl+C（手机长按复制）就行</div>' +
      '<textarea class="cf-text" readonly></textarea>' +
      '<div class="cf-foot">' +
      '<button type="button" class="btn btn-sm cf-all">再全选一次</button>' +
      '<button type="button" class="btn btn-sm cf-close">关掉</button>' +
      "</div></div>";
    document.body.appendChild(wrap);
    const ta = wrap.querySelector(".cf-text");
    ta.value = text;
    wrap.querySelector(".cf-all").onclick = function () {
      ta.focus();
      ta.select();
    };
    wrap.querySelector(".cf-close").onclick = function () {
      wrap.remove();
    };
    ta.focus();
    ta.select();
  },

  // 写剪贴板。面板多半跑在 http 上，navigator.clipboard 在那种环境是禁用的，
  // 所以必须有老办法兜底，否则用户点了半天没反应。
  async writeClipboard(text) {
    if (navigator.clipboard && navigator.clipboard.writeText && window.isSecureContext) {
      try {
        await navigator.clipboard.writeText(text);
        return;
      } catch (e) {
        /* 继续走老办法 */
      }
    }
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.left = "-9999px";
    document.body.appendChild(ta);
    ta.select();
    let ok = false;
    try {
      ok = document.execCommand("copy");
    } finally {
      ta.remove();
    }
    if (!ok) throw new Error("浏览器拦了复制，手动选中也能粘");
  },

  // 确认框（hideCancel:true 时只留一个「知道了」按钮，用于纯通知）
  confirmDialog({ title = "确认操作", message = "确定要执行该操作吗？", danger = true, okText = "确定", cancelText = "先不", hideCancel = false } = {}) {
    return new Promise((resolve) => {
      const mask = Sanyi._createModal(
        `<div class="modal" style="width:420px">
          <div class="modal-head"><h3>${title}</h3><button class="close" data-close>×</button></div>
          <div class="modal-body"><p style="color:var(--text-2);line-height:1.8">${message}</p></div>
          <div class="modal-foot">
            ${hideCancel ? "" : `<button class="btn" data-close>${cancelText}</button>`}
            <button class="btn ${danger ? "btn-danger" : "btn-primary"}" data-ok>${okText}</button>
          </div>
        </div>`
      );
      mask.querySelector("[data-ok]").onclick = () => {
        mask.remove();
        resolve(true);
      };
      mask.querySelectorAll("[data-close]").forEach((b) => {
        b.onclick = () => {
          mask.remove();
          resolve(false);
        };
      });
      mask.onclick = (e) => {
        if (e.target === mask) {
          mask.remove();
          resolve(false);
        }
      };
    });
  },

  // 通用表单弹窗
  // fields 支持 advanced:true —— 这类字段收进「高级设置（不懂就别动）」折叠区，
  // 新手只看到最必要的两三项，不会被一堆技术参数吓到。
  // desc：弹窗顶部的一段说明。像"连外部库"这种，不讲一句用户不知道
  // 库和账号得在人家那台机器上先建好，会一直以为是面板没做好。
  formDialog({ title = "表单", desc = "", fields = [], onSubmit, submitText = "确定", cancelText = "先不" } = {}) {
    // 所有文案一律转义：字段里可能带文件名、库名等外部可控内容，
    // 直接拼进 innerHTML 会被构造成标签注入。
    const renderField = (f) => {
      const val = Sanyi.escAttr(f.value || "");
      const label = Sanyi.esc(f.label);
      const name = Sanyi.escAttr(f.name);
      const ph = Sanyi.escAttr(f.placeholder || "");
      const hint = f.hint ? `<span class="hint">${Sanyi.esc(f.hint)}</span>` : "";
      if (f.type === "textarea") {
        // maxlength：像公告这种后端 500 字上限，前端就挡住，别让人写完才被驳回白写一遍
        const ml = f.maxlength ? ` maxlength="${Number(f.maxlength) || ""}"` : "";
        return `<div class="field"><label>${label}</label><textarea name="${name}" placeholder="${ph}"${ml}>${Sanyi.esc(f.value || "")}</textarea>${hint}</div>`;
      }
      if (f.type === "select") {
        const opts = (f.options || [])
          .map((o) => `<option value="${Sanyi.escAttr(o.value)}" ${String(o.value) === String(f.value || "") ? "selected" : ""}>${Sanyi.esc(o.label)}</option>`)
          .join("");
        return `<div class="field"><label>${label}</label><select name="${name}">${opts}</select>${hint}</div>`;
      }
      // readonly：像"网站目录"这种建好就不该动的东西，显示出来让人看见，但不许改
      return `<div class="field"><label>${label}</label><input name="${name}" type="${Sanyi.escAttr(f.type || "text")}" value="${val}" placeholder="${ph}"${f.readonly ? " readonly" : ""}/>${hint}</div>`;
    };

    const basic = fields.filter((f) => !f.advanced).map(renderField).join("");
    const adv = fields.filter((f) => f.advanced).map(renderField).join("");
    const html = (desc ? `<div class="form-desc">${Sanyi.esc(desc)}</div>` : "") + basic + (adv
      ? `<details class="adv-box"><summary>高级设置（不懂就别动）</summary><div class="adv-body">${adv}</div></details>`
      : "");

    const mask = Sanyi._createModal(
      `<div class="modal">
        <div class="modal-head"><h3>${Sanyi.esc(title)}</h3><button class="close" data-close>×</button></div>
        <div class="modal-body"><form id="f-dialog">${html}</form></div>
        <div class="modal-foot">
          <button class="btn" data-close>${Sanyi.esc(cancelText)}</button>
          <button class="btn btn-primary" data-submit>${Sanyi.esc(submitText)}</button>
        </div>
      </div>`
    );

    mask.querySelector("[data-submit]").onclick = async () => {
      const form = mask.querySelector("#f-dialog");
      const data = {};
      fields.forEach((f) => {
        data[f.name] = (form.elements[f.name] || {}).value || "";
      });
      if (onSubmit) {
        const ok = await onSubmit(data, mask);
        if (ok !== false) mask.remove();
      }
    };
    mask.querySelectorAll("[data-close]").forEach((b) => {
      b.onclick = () => mask.remove();
    });
    mask.onclick = (e) => {
      if (e.target === mask) mask.remove();
    };
    return mask;
  },

  _createModal(inner) {
    const mask = document.createElement("div");
    mask.className = "modal-mask show";
    mask.innerHTML = inner;
    document.body.appendChild(mask);
    return mask;
  },

  // 格式化字节
  fmtSize(n) {
    if (!n && n !== 0) return "-";
    const units = ["B", "KB", "MB", "GB", "TB"];
    let i = 0;
    while (n >= 1024 && i < units.length - 1) {
      n /= 1024;
      i++;
    }
    return `${n.toFixed(i === 0 ? 0 : 1)} ${units[i]}`;
  },

  // 转义 HTML 属性值（比 esc 多转义单引号，放进 data-* 更保险）
  escAttr(str) {
    return Sanyi.esc(str).replace(/'/g, "&#39;");
  },

  // 页面里那些"平时藏着、用到才露"的块，模板上写的是 class="hidden"，
  // 而 .hidden 在样式表里是 display:none !important——光把 style.display 置空压不过它，
  // 块永远露不出来（升级按钮、备份进度、镜像设置框都栽在这）。统一走这两个函数。
  show(el) {
    if (!el) return;
    el.classList.remove("hidden");
    el.style.display = "";
  },

  hide(el) {
    if (!el) return;
    el.classList.add("hidden");
    el.style.display = "none";
  },

  // 转义 HTML
  esc(str) {    return String(str == null ? "" : str)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  },

  // ---------- 顶栏「自动更新」按钮 ----------
  // 摆在这儿是为了"不用找"：有新版会自己亮，点一下就装，不用钻进设置页。
  // 每开一页都去问一次远端既慢又容易被限流，结果记在本地半小时；
  // 半小时是权衡：太久会出现"新版发了顶栏还看不见"，太短则每页都去打一次远端。
  // 点按钮时强制重查，所以想马上知道有没有新版，点它就行。
  _updInfo: null,

  // 页面自报的版本号：缓存里记的是"问的时候是哪一版"，升完版这条缓存就作废，
  // 否则刚升到 1.12.0 的页面还会继续亮着"升到 1.12.0"。
  _updVer() {
    const m = document.querySelector('meta[name="sanyi-version"]');
    return m ? (m.getAttribute("content") || "") : "";
  },

  _updCached() {
    try {
      const c = JSON.parse(localStorage.getItem("sanyi.upd.v1") || "null");
      if (!c || !c.r) return null;
      if (c.ver !== Sanyi._updVer()) return null;
      if (Date.now() - c.at > 30 * 60 * 1000) return null;
      return c.r;
    } catch (e) {}
    return null;
  },

  async _updCheck(force) {
    if (!force) {
      const c = Sanyi._updCached();
      if (c) return c;
    }
    const r = await Sanyi.api("/api/update/check");
    try { localStorage.setItem("sanyi.upd.v1", JSON.stringify({ at: Date.now(), ver: Sanyi._updVer(), r: r })); } catch (e) {}
    return r;
  },

  // 顶栏那个升级按钮：没新版就整个藏着，有新版才露出来。
  // 一直摆着个版本号，用户点一下发现"已经最新"，等于白点一次。
  _updPaint(d) {
    const chip = document.getElementById("upd-chip");
    const txt = document.getElementById("upd-chip-text");
    if (!chip || !txt) return;
    if (d && d.has_update && d.latest) {
      Sanyi._updInfo = d;
      txt.textContent = "升到 v" + d.latest;
      chip.hidden = false;
      chip.classList.add("upd-new");
      chip.title = "有新版本 v" + d.latest + "，点一下看看更新了什么";
    } else {
      Sanyi._updInfo = null;
      chip.hidden = true;
      chip.classList.remove("upd-new", "upd-busy");
    }
  },

  // 把 Release 里的更新说明变成能看的几行。
  // 只做最土的三件事：标题加粗、`代码`换个底色、列表项前面加个点。
  // 全文先转义再加工——更新说明是从网上拿的，不能当 HTML 直接塞进页面。
  _updNotes(d) {
    const raw = (d && d.notes) ? String(d.notes) : "";
    if (!raw.trim()) {
      return '<div style="color:var(--text-3)">这次主要是内部修补，没有需要你知道的改动。</div>';
    }
    const lines = raw.split("\n").slice(0, 60).join("\n");
    return Sanyi.esc(lines)
      .replace(/^###\s*(.+)$/gm, '<div style="font-weight:600;margin:10px 0 4px">$1</div>')
      .replace(/^##\s*(.+)$/gm, '<div style="font-weight:600;margin:10px 0 4px">$1</div>')
      .replace(/^\*\*(.+?)\*\*$/gm, '<div style="font-weight:600;margin:10px 0 4px">$1</div>')
      .replace(/\*\*(.+?)\*\*/g, "<b>$1</b>")
      .replace(/`([^`]+)`/g, '<span style="background:rgba(127,127,127,.16);padding:0 4px;border-radius:3px">$1</span>')
      .replace(/^-\s+(.+)$/gm, '<div style="padding-left:14px;text-indent:-10px">· $1</div>')
      .replace(/\n{2,}/g, "<br>")
      .replace(/\n/g, "<br>");
  },

  async _updRefresh(force) {
    try {
      const d = await Sanyi._updCheck(force);
      Sanyi._updPaint(d);
    } catch (e) {
      // 查不到就当没新版：可能没网、可能只在 GitHub 上被墙。
      // 顶栏保持版本号，不弹错——一个查更新失败不该盖住用户正在干的事。
    }
  },

  async updateChipClick() {
    const chip = document.getElementById("upd-chip");
    const txt = document.getElementById("upd-chip-text");
    if (!chip || chip.classList.contains("upd-busy")) return;
    let d = Sanyi._updInfo;
    if (!d) {
      chip.classList.add("upd-busy");
      if (txt) txt.textContent = "正在查…";
      try {
        d = await Sanyi._updCheck(true);
      } catch (e) {
        chip.classList.remove("upd-busy");
        if (txt) txt.textContent = "v" + ((d && d.current) || "");
        return Sanyi.toast("连不上升级服务器：" + e.message, "error");
      }
      chip.classList.remove("upd-busy");
      Sanyi._updPaint(d);
      if (!d.has_update) {
        return Sanyi.toast("已经是最新版本了（v" + d.current + "），不用动", "success");
      }
      d = Sanyi._updInfo;
    }
    // 先让人看清楚"这次都改了什么"，再决定升不升。
    const ok = await Sanyi.confirmDialog({
      title: "有新版本 v" + d.latest + "（现在是 v" + d.current + "）",
      message:
        '<div style="max-height:320px;overflow:auto;padding-right:6px;font-size:13px;line-height:1.75">' +
        Sanyi._updNotes(d) +
        "</div>" +
        '<div style="margin-top:12px;padding-top:10px;border-top:1px solid var(--border-soft);font-size:12px;color:var(--text-3)">' +
        "点「开始升级」：面板自己下载、核对、重启一次。重启那几十秒页面打不开是正常的；万一新版起不来，会自动退回现在这版。" +
        "</div>",
      okText: "开始升级",
      cancelText: "先不升",
      danger: false,
    });
    if (!ok) return;
    let ret = null;
    try {
      ret = await Sanyi.api("/api/update/apply", "POST", {});
    } catch (e) {
      return Sanyi.toast(e.message, "error");
    }
    if (ret && ret.already_latest) {
      return Sanyi.toast("已经是最新版了（v" + (ret.current || "") + "），不用动", "success");
    }
    Sanyi.toast("开始升级，别关页面");
    Sanyi._updPoll(d.latest);
  },

  _updPoll(latest) {
    const chip = document.getElementById("upd-chip");
    const txt = document.getElementById("upd-chip-text");
    const want = String(latest || "").replace(/^v/i, "");
    if (chip) { chip.classList.add("upd-busy"); chip.classList.remove("upd-new"); }
    if (txt) txt.textContent = "正在升级…";
    const started = Date.now();
    const tick = async () => {
      if (Date.now() - started > 240000) {
        if (chip) chip.classList.remove("upd-busy");
        if (txt) txt.textContent = "v…";
        return Sanyi.toast("等了 4 分钟没回话。刷新页面看版本变没变：变了就是升好了，没变就再点一次", "error");
      }
      try {
        const s = await Sanyi.api("/api/update/status");
        const cur = String(s.current || "").replace(/^v/i, "");
        if (want && cur === want) {
          try { localStorage.removeItem("sanyi.upd.v1"); } catch (e) {}
          // 留个记号：刷新之后由顶栏接着显示"已升到 vX"，
          // 不然 toast 一闪就没，人只看到页面刷了一下，以为没升级（2026-12-30 报过来的）。
          try { localStorage.setItem("sanyi.upd.justdone", JSON.stringify({ ver: cur, at: Date.now() })); } catch (e) {}
          if (txt) txt.textContent = "已升到 v" + cur;
          if (chip) chip.classList.remove("upd-busy");
          Sanyi.toast("升到 v" + cur + " 了，页面马上刷新", "success");
          setTimeout(() => location.reload(), 3200);
          return;
        }
        const r = s.result;
        if (r && (r.phase === "FAIL" || r.phase === "ROLLBACK")) {
          if (chip) chip.classList.remove("upd-busy");
          if (txt) txt.textContent = "v" + cur;
          return Sanyi.toast("这次没升成，已经退回 v" + cur + "，面板照旧能用", "error");
        }
      } catch (e) {
        // 面板正在重启，连不上是预期内的，接着等
      }
      setTimeout(tick, 2500);
    };
    tick();
  },
};

/* 顶栏实时时钟 */
function startClock() {
  const el = document.getElementById("sys-clock");
  if (!el) return;
  const tick = () => {
    el.textContent = new Date().toLocaleString("zh-CN", { hour12: false });
  };
  tick();
  setInterval(tick, 1000);
}
document.addEventListener("DOMContentLoaded", startClock);

/* 深色 / 浅色切换：记住选择，刷新、换页都不丢 */
function startThemeToggle() {
  const btn = document.getElementById("theme-toggle");
  if (!btn) return;
  btn.addEventListener("click", () => {
    const cur = document.documentElement.getAttribute("data-theme") === "dark" ? "dark" : "light";
    const next = cur === "dark" ? "light" : "dark";
    document.documentElement.setAttribute("data-theme", next);
    try { localStorage.setItem("sanyi-theme", next); } catch (e) {}
    if (typeof Sanyi !== "undefined" && Sanyi.toast) {
      Sanyi.toast(next === "dark" ? "已切到深色" : "已切到浅色");
    }
  });
}
document.addEventListener("DOMContentLoaded", startThemeToggle);

/* 打开任何一页都顺手看一眼有没有新版：有就点亮顶栏那个按钮。
   延迟 1.5 秒再问，别跟首屏内容抢带宽；查不到就算了，不打扰用户。 */
document.addEventListener("DOMContentLoaded", () => {
  const chip = document.getElementById("upd-chip");
  if (!chip) return;
  // 刚升完级刷新回来的这一趟：先把"已升到 vX"摆十几秒，衔接刷新前那条 toast。
  try {
    const done = JSON.parse(localStorage.getItem("sanyi.upd.justdone") || "null");
    if (done && done.ver && Date.now() - done.at < 10 * 60 * 1000) {
      const txt = document.getElementById("upd-chip-text");
      if (txt) txt.textContent = "已升到 v" + done.ver;
      chip.hidden = false;
      chip.classList.add("upd-new");
      try { localStorage.removeItem("sanyi.upd.justdone"); } catch (e) {}
      setTimeout(() => {
        chip.classList.remove("upd-new");
        chip.hidden = true;
      }, 15000);
      return;
    }
  } catch (e) {}
  setTimeout(() => {
    if (typeof Sanyi !== "undefined" && Sanyi._updRefresh) Sanyi._updRefresh(false);
  }, 1500);
});
