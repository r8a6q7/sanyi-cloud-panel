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
  toast(msg, type = "success") {
    let box = document.getElementById("toast-box");
    if (!box) {
      box = document.createElement("div");
      box.id = "toast-box";
      document.body.appendChild(box);
    }
    const t = document.createElement("div");
    t.className = `toast ${type}`;
    t.textContent = msg;
    box.appendChild(t);
    setTimeout(() => {
      t.style.opacity = "0";
      t.style.transition = "opacity .3s";
      setTimeout(() => t.remove(), 300);
    }, 2800);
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
      if (f.type === "textarea")
        return `<div class="field"><label>${label}</label><textarea name="${name}" placeholder="${ph}">${Sanyi.esc(f.value || "")}</textarea>${hint}</div>`;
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

  // 转义 HTML
  esc(str) {
    return String(str == null ? "" : str)
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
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
