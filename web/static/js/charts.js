/* =========================================================================
   三亿控云 - 轻量 Canvas 图表
   无第三方依赖的多系列折线图，用于 CPU / 内存 / 网络实时曲线
   ========================================================================= */

(function (global) {
  function LineChart(canvas, options) {
    this.canvas = canvas;
    this.ctx = canvas.getContext("2d");
    this.options = Object.assign(
      {
        series: [], // [{name, color, data:[...]}]
        labels: [],
        height: 220,
        fill: true,
        gridLines: 4,
        ySuffix: "%",
      },
      options || {}
    );
    this._resize();
  }

  LineChart.prototype._resize = function () {
    const { width, height } = this.canvas.getBoundingClientRect();
    const dpr = window.devicePixelRatio || 1;
    this.canvas.width = Math.max(100, width) * dpr;
    this.canvas.height = this.options.height * dpr;
    this.ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    this.w = Math.max(100, width);
    this.h = this.options.height;
  };

  LineChart.prototype.render = function () {
    const ctx = this.ctx;
    const { w, h } = this;
    const o = this.options;
    const padL = 8,
      padR = 8,
      padT = 18,
      padB = 24;

    ctx.clearRect(0, 0, w, h);
    ctx.font = "11px -apple-system, 'Microsoft YaHei', sans-serif";

    // 网格与 Y 轴刻度
    const gridN = o.gridLines;
    ctx.strokeStyle = "rgba(38,48,64,.6)";
    ctx.fillStyle = "rgba(155,167,180,.75)";
    ctx.lineWidth = 1;
    ctx.textAlign = "right";
    for (let i = 0; i <= gridN; i++) {
      const y = padT + ((h - padT - padB) * i) / gridN;
      ctx.beginPath();
      ctx.moveTo(padL, y);
      ctx.lineTo(w - padR, y);
      ctx.stroke();
      const val = Math.round((100 / gridN) * (gridN - i));
      ctx.fillText(val + (o.ySuffix || ""), w - padR - 6, y + 3);
    }

    // 数据区间
    const plotW = w - padL - padR;
    const plotH = h - padT - padB;

    o.series.forEach((s, si) => {
      const data = s.data || [];
      if (data.length < 2) return;
      const max = Math.max(100, ...data);
      const stepX = plotW / (data.length - 1);
      const points = data.map((v, i) => {
        const x = padL + i * stepX;
        const y = padT + plotH - (Math.min(v, max) / max) * plotH;
        return [x, y];
      });

      // 填充
      if (o.fill && si === 0) {
        const grad = ctx.createLinearGradient(0, padT, 0, padT + plotH);
        grad.addColorStop(0, this._rgba(s.color, 0.28));
        grad.addColorStop(1, this._rgba(s.color, 0));
        ctx.beginPath();
        ctx.moveTo(points[0][0], padT + plotH);
        points.forEach((p) => ctx.lineTo(p[0], p[1]));
        ctx.lineTo(points[points.length - 1][0], padT + plotH);
        ctx.closePath();
        ctx.fillStyle = grad;
        ctx.fill();
      }

      // 折线
      ctx.beginPath();
      ctx.strokeStyle = s.color;
      ctx.lineWidth = 2;
      ctx.lineJoin = "round";
      ctx.lineCap = "round";
      points.forEach((p, i) => (i ? ctx.lineTo(p[0], p[1]) : ctx.moveTo(p[0], p[1])));
      ctx.stroke();

      // 最近点
      const last = points[points.length - 1];
      ctx.beginPath();
      ctx.arc(last[0], last[1], 3, 0, Math.PI * 2);
      ctx.fillStyle = s.color;
      ctx.fill();

      // 最新值标签
      ctx.textAlign = "left";
      ctx.fillStyle = s.color;
      const val = data[data.length - 1];
      ctx.fillText(`${s.name} ${Number(val).toFixed(1)}${o.ySuffix || ""}`, last[0] + 8, last[1] - 6);
    });
  };

  LineChart.prototype._rgba = function (hex, a) {
    hex = hex.replace("#", "");
    if (hex.length === 3) hex = hex.split("").map((c) => c + c).join("");
    const r = parseInt(hex.slice(0, 2), 16);
    const g = parseInt(hex.slice(2, 4), 16);
    const b = parseInt(hex.slice(4, 6), 16);
    return `rgba(${r},${g},${b},${a})`;
  };

  LineChart.prototype.resize = function () {
    this._resize();
    this.render();
  };

  global.LineChart = LineChart;
})(window);
