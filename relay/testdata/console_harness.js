// 控制台脚本检查工具(go test ./relay -run TestConsole 调起)。
//
// 把 app.js 载入带桩的 DOM,按真实使用路径喂入恶意数据(Agent 清单、SSE 事件、批量进度、
// 任务历史、上传响应),记录每一次 innerHTML 赋值,再逐个做属性级解析:标签名、属性名、
// 属性值是否带引号、img 的 src、style 里有没有 url(——只要有一处动态插值没转义,解析出来
// 就会多出一个属性或一个多余的标签。
//
// 用法: node console_harness.js <app.js 路径>
// 退出码: 0 = 无违规;1 = 有违规;2 = 工具自身出错。
"use strict";
const fs = require("fs");
const vm = require("vm");

if (!process.argv[2]) {
  console.error("usage: node console_harness.js <app.js>");
  process.exit(2);
}
const src = fs.readFileSync(process.argv[2], "utf8");

const harnessErrors = [];
process.on("uncaughtException", (e) => { harnessErrors.push("uncaughtException: " + (e && e.stack || e)); });
process.on("unhandledRejection", (e) => { harnessErrors.push("unhandledRejection: " + (e && e.stack || e)); });

// ---- 恶意载荷(每个汇点一个独立标记,违规报告能指回具体字段) ----
const TAG = (m) => "<img src=x onerror=" + m + "()>";       // 未转义的文本插值 → 多出一个 img 标签
const BRK = (m) => '1" onmouseover="' + m + '()" x="';      // 属性值里闭合引号 → 多出一个事件属性
const JS = (m) => "javascript:" + m + "()";                  // URL 类属性
const SVG = (m) => "<svg onload=" + m + "()>";

// ---- 记录 ----
const records = [];      // 每次 innerHTML 赋值
const violations = [];
const calls = [];        // fetch 调用
const clicks = [];       // 元素上的 click()(SIEM 导出用隐藏 <a download> 落盘——第五轮第三十六批)
const opens = [];        // window.open 调用
const objectURLs = [];   // URL.createObjectURL 发出去的 blob
const revokedURLs = [];  // URL.revokeObjectURL
const formSubmits = [];  // <form>.submit()(文件下载走隐藏表单 POST——第五轮第三十七批)
const sources = [];      // EventSource 实例
let phase = "startup";
const setPhase = (p) => { phase = p; };
function record(el, html) { records.push({ phase, id: el.id || el.tagName, html }); }

// ---- DOM 桩 ----
const registry = new Map();
const ID_RE = /\sid="([^"]*)"/g;
function decodeEntities(s) {
  return s.replace(/&(amp|lt|gt|quot|#39);/g, (m, k) => ({ amp: "&", lt: "<", gt: ">", quot: '"', "#39": "'" }[k]));
}
function makeEl(tag, id) {
  const classes = new Set();
  const el = {
    tagName: String(tag).toUpperCase(), _id: id || "", style: {}, dataset: {}, value: "", checked: false,
    disabled: false, files: [], children: [], parent: null, _html: "", _text: "", _listeners: {},
    colSpan: 1, scrollHeight: 0, scrollTop: 0, href: "", download: "",
    method: "", action: "", target: "", name: "", contentDocument: null,
    classList: {
      add(...c) { c.forEach((x) => classes.add(x)); },
      remove(...c) { c.forEach((x) => classes.delete(x)); },
      contains(c) { return classes.has(c); },
    },
    appendChild(c) { el.children.push(c); c.parent = el; return c; },
    prepend(c) { el.children.unshift(c); c.parent = el; return c; },
    after(c) {
      if (!el.parent) return c;
      const i = el.parent.children.indexOf(el);
      el.parent.children.splice(i < 0 ? el.parent.children.length : i + 1, 0, c);
      c.parent = el.parent;
      return c;
    },
    remove() {
      if (!el.parent) return;
      const i = el.parent.children.indexOf(el);
      if (i >= 0) el.parent.children.splice(i, 1);
      el.parent = null;
    },
    querySelector(sel) { return findAll(el, sel)[0] || null; },
    querySelectorAll(sel) { return findAll(el, sel); },
    addEventListener(type, fn) { (el._listeners[type] = el._listeners[type] || []).push(fn); },
    focus() {}, click() { clicks.push({ phase, tag: el.tagName, href: el.href, download: el.download }); },
    submit() { formSubmits.push({ phase, method: el.method, action: el.action, target: el.target }); },
    removeChild(c) { c.remove(); return c; }, // 真实浏览器有;桩里原先没有(第三十七批补——修前的下载代码用它拿掉隐藏链接)
  };
  Object.defineProperty(el, "id", {
    get() { return el._id; },
    set(v) { el._id = String(v); registry.set(el._id, el); },
  });
  Object.defineProperty(el, "className", {
    get() { return Array.from(classes).join(" "); },
    set(v) { classes.clear(); String(v).split(/\s+/).filter(Boolean).forEach((c) => classes.add(c)); },
  });
  Object.defineProperty(el, "innerHTML", {
    get() { return el._html; },
    set(v) {
      el._html = String(v);
      el.children = [];
      record(el, el._html);
      // 页面脚本靠 innerHTML 造出来的元素(<pre id="shell-content">、<input id="shell-input">)
      let m;
      ID_RE.lastIndex = 0;
      while ((m = ID_RE.exec(el._html))) {
        if (registry.has(m[1])) continue;
        const child = makeEl("div", m[1]);
        child.parent = el;
        el.children.push(child);
      }
    },
  });
  Object.defineProperty(el, "outerHTML", { get() { return el._html; } });
  Object.defineProperty(el, "textContent", {
    get() { return el._text; },
    set(v) { el._text = String(v); },
  });
  if (id) el.id = id;
  return el;
}
function findAll(root, sel) {
  const out = [];
  const visit = (n) => {
    n.children.forEach((c) => {
      if (sel[0] === "." ? c.classList.contains(sel.slice(1)) : sel[0] === "#" ? c.id === sel.slice(1) : c.tagName === sel.toUpperCase()) out.push(c);
      visit(c);
    });
  };
  visit(root);
  return out;
}

const STATIC_IDS = ["setup-overlay", "install-cmd", "relay-ip", "agent-count", "agent-list", "relay-info",
  "page-overview", "metrics-panel", "result-stream", "page-ops", "task-form-host", "batch-tag", "batch-cmd",
  "batch-timeout", "batch-retries", "batch-progress", "batch-summary", "batch-eta", "batch-bar", "batch-targets",
  "shell-open-btn", "shell-panel", "terminal", "xfer-upload-path", "xfer-file-input", "xfer-download-path",
  "xfer-progress", "page-history", "hist-status", "hist-type", "hist-agent", "hist-agent-list", "hist-table",
  "hist-tbody", "hist-prev", "hist-pageinfo", "hist-next", "page-audit", "audit-since", "audit-event",
  "audit-agent", "audit-tbody", "audit-prev", "audit-pageinfo", "audit-next", "audit-note"];
const byId = (id) => registry.get(id) || null;
STATIC_IDS.forEach((id) => makeEl("div", id));
const placeholder = makeEl("div", "");
placeholder.className = "empty small";
byId("result-stream").appendChild(placeholder);

// ---- 定时器桩(setTimeout 攒起来由工具按需触发;setInterval 不自动跑) ----
const timeouts = [];
const intervals = [];
function runTimeouts() { timeouts.splice(0).forEach((fn) => { try { fn(); } catch (e) { violations.push({ phase, rule: "exception", detail: String(e && e.stack || e) }); } }); }
// 只跑从 mark 起攒下的定时器(某个阶段自己看的)
function runTimeoutsFrom(mark) { timeouts.splice(mark).forEach((fn) => { try { fn(); } catch (e) { violations.push({ phase, rule: "exception", detail: String(e && e.stack || e) }); } }); }

// ---- 网络桩 ----
const routes = new Map();
function fakeFetch(url, opts) {
  const u = new URL(String(url), "http://relay.example");
  const key = u.pathname.replace(/^\/rmm/, "") + u.search;
  calls.push({ phase, method: (opts && opts.method) || "GET", key, body: opts && opts.body });
  const h = routes.get(key) || routes.get(u.pathname.replace(/^\/rmm/, ""));
  const data = typeof h === "function" ? h(u, opts) : h;
  const status = data && data.__status ? data.__status : 200;
  const ok = status >= 200 && status < 300;
  // headers / blob:SIEM 导出走 fetch(第五轮第三十六批)——路由数据里用 __headers 给应答头
  return Promise.resolve({ ok, status, json: async () => (ok ? data : data || {}), text: async () => JSON.stringify(data || {}),
    headers: { get: (k) => (data && data.__headers && data.__headers[k]) || null }, blob: async () => ({ __blob: true }) });
}
let lastXHR = null;
class FakeXMLHttpRequest {
  constructor() { this.upload = {}; this.responseText = ""; this.status = 0; this.headers = {}; lastXHR = this; }
  open(m, u) { this.method = m; this.url = u; }
  setRequestHeader(k, v) { this.headers[k] = v; }
  send(body) { this.body = body; }
}
class FakeEventSource {
  constructor(url) { this.url = url; this.listeners = {}; this.closed = false; sources.push(this); }
  addEventListener(type, fn) { (this.listeners[type] = this.listeners[type] || []).push(fn); }
  close() { this.closed = true; }
  emit(type, data) {
    const payload = typeof data === "string" ? data : JSON.stringify({ data });
    (this.listeners[type] || []).forEach((fn) => {
      try { fn({ data: payload }); } catch (e) { violations.push({ phase, rule: "exception", detail: type + " 监听器抛出: " + String(e && e.stack || e) }); }
    });
  }
}

// ---- 沙箱 ----
const storage = new Map();
const sandbox = {
  console: { log() {}, error(...a) { harnessErrors.push("console.error: " + a.map(String).join(" ")); }, warn() {}, info() {} },
  setTimeout: (fn) => { timeouts.push(fn); return timeouts.length; },
  clearTimeout() {},
  setInterval: (fn) => { intervals.push(fn); return 10000 + intervals.length; },
  clearInterval() {},
  fetch: fakeFetch,
  EventSource: FakeEventSource,
  XMLHttpRequest: FakeXMLHttpRequest,
  btoa: (s) => Buffer.from(s, "binary").toString("base64"),
  atob: (s) => Buffer.from(s, "base64").toString("binary"),
  location: { pathname: "/", search: "", hostname: "relay.example", port: "", hash: "" },
  history: { replaceState() {} },
  localStorage: { getItem: (k) => (storage.has(k) ? storage.get(k) : null), setItem: (k, v) => storage.set(k, String(v)), removeItem: (k) => storage.delete(k) },
  navigator: {},
  alert(msg) { calls.push({ phase, alert: String(msg) }); },
  prompt() { return null; },
  confirm() { return true; },
  open(url) { opens.push({ phase, url: String(url) }); },
  URL: {
    createObjectURL(b) { objectURLs.push(b); return "blob:mock-" + objectURLs.length; },
    revokeObjectURL(u) { revokedURLs.push(u); },
  },
  TextDecoder: TextDecoder, // Node 自带,与浏览器的同名同用法(第五轮第三十九批:file(读)任务的内容按字节解)
};
sandbox.window = sandbox;
sandbox.document = {
  cookie: "",
  body: makeEl("body", ""),
  createElement: (tag) => makeEl(tag, ""),
  createTextNode: (t) => { const e = makeEl("#text", ""); e._text = String(t); return e; },
  getElementById: byId,
  querySelector: (sel) => findAll(sandbox.document.body, sel)[0] || null,
  querySelectorAll: (sel) => findAll(sandbox.document.body, sel),
};
vm.createContext(sandbox);

const flush = async () => { for (let i = 0; i < 30; i++) await new Promise((r) => setImmediate(r)); };
const guard = (name, fn) => {
  try { fn(); } catch (e) { violations.push({ phase, rule: "exception", detail: name + ": " + String(e && e.stack || e) }); }
};

const NOW = Date.now();
const EVIL_AGENT = {
  agent_id: "agent-" + TAG("boomAgentId"),
  hostname: TAG("boomHost"),
  os: SVG("boomOs"),
  version: '1.2.3" onerror="boomVer()',
  online_since: NOW,
  capabilities: [TAG("boomCap"), "powershell"],
  tags: { [TAG("boomTagK")]: TAG("boomTagV") },
};
const GOOD_IMG = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==";

async function main() {
  // ---- 启动:refreshAgents + subscribeSSE + refreshMetrics ----
  routes.set("/api/agents", { agents: [EVIL_AGENT] });
  routes.set("/api/metrics", {
    agents_online: TAG("boomMetricOnline"), tasks_submitted: BRK("boomMetricSub"), uptime_seconds: JS("boomMetricUp"),
  });
  routes.set("/api/bootstrap", {});
  vm.runInContext(src, sandbox, { filename: "app.js" });
  await flush();

  // ---- SSE:agent_online / agent_offline(坏帧不抛) ----
  setPhase("sse-agents");
  sources[0].emit("agent_online", EVIL_AGENT);
  sources[0].emit("agent_online", "{not json");
  sources[0].emit("agent_online", { data: { agent_id: null, hostname: TAG("boomNoId") } });
  sources[0].emit("agent_offline", "garbage[");
  await flush();
  // agent_offline 的真实形状:{"agent_id":"...","data":null,"ts":...}(Relay 的 handleSSE 把载荷放在 data 下,
  // 这一帧没有载荷)。此前页面只认 data.agent_id,整帧被丢掉——列表里的 Agent 从不因掉线而消失(第五轮第三十九批)。
  sources[0].emit("agent_online", { agent_id: "agent-gone", hostname: "gone", capabilities: [] });
  await flush();
  const listText = () => byId("agent-list").innerHTML + byId("agent-list").children.map((c) => c.innerHTML).join("\n");
  if (!listText().includes("agent-gone")) violations.push({ phase, rule: "agent-offline", detail: "harness: agent-gone 没进列表" });
  sources[0].emit("agent_offline", JSON.stringify({ agent_id: "agent-gone", data: null, ts: NOW }));
  await flush();
  if (listText().includes("agent-gone")) {
    violations.push({ phase, rule: "agent-offline", detail: "收到 agent_offline(agent_id 在顶层)之后,掉线的 Agent 还在列表里" });
  }

  // ---- hello:重连后补拉近期结果——不是本页提交的任务也要渲染成结果卡片,不能是一串 JSON ----
  setPhase("hello-refresh");
  routes.set("/api/tasks", { tasks: [
    { request: { task_id: "t-old-done", type: "powershell", agent_id: "a" }, status: "completed" },
    { request: { task_id: "t-old-fail", type: "powershell", agent_id: "a" }, status: "failed" },
    { status: "completed" },
  ] });
  sources[0].emit("hello", {});
  await flush();
  expectCard("result-t-old-done", "✓ 成功");
  expectCard("result-t-old-fail", "✗ 失败");

  // ---- 从控制台自己下发一个任务 → pending(取消按钮)→ 进度 → 结果 ----
  setPhase("submit");
  const item = byId("agent-list").children.find((c) => c.innerHTML.includes("agent-"));
  if (!item || typeof item.onclick !== "function") {
    violations.push({ phase, rule: "harness", detail: "Agent 列表项不可点击" });
  } else {
    guard("点击 Agent 列表项", () => item.onclick());
    // 真浏览器里 <select> 的 value 默认是第一个 option;桩里要显式给
    byId("task-type").value = "powershell";
    guard("__renderFields", () => sandbox.__renderFields());
    byId("task-timeout").value = "30";
    byId("f-command").value = "whoami";
    routes.set("/api/tasks", (u, o) => ({ ok: true }));
    guard("__submitTask", () => sandbox.__submitTask());
    // POST 是同步发出的,此刻响应还没回来;让进度事件抢在响应前面到(真实浏览器里量到过
    // 337ms 对 356ms)——同一任务只能有一张卡片
    const postedEarly = calls.filter((c) => c.key === "/api/tasks" && c.method === "POST").pop();
    const ownID = postedEarly && JSON.parse(postedEarly.body).task_id;
    if (!ownID) violations.push({ phase, rule: "harness", detail: "没有捕获到控制台自己生成的 task_id" });
    sources[0].emit("task_progress", { task_id: ownID, step: "started", message: "早于提交响应的进度", percent: 10 });
    await flush();
    {
      const dup = byId("result-stream").children.filter((c) => c.id === "result-" + ownID).length;
      if (dup !== 1) violations.push({ phase, rule: "duplicate-card", detail: "进度先于提交响应到达后,同一任务有 " + dup + " 张卡片(应为 1)" });
    }

    // 取消按钮:点击后发给 Relay 的 task_id 必须原样往返
    setPhase("cancel-click");
    const stream = byId("result-stream");
    const clickHandlers = (stream._listeners.click || []);
    if (!clickHandlers.length) {
      violations.push({ phase, rule: "cancel-not-delegated", detail: "#result-stream 上没有委托的点击监听(取消按钮不可用)" });
    } else {
      const card = stream.children.find((c) => c.id === "result-" + ownID);
      const m = card && /data-cancel="([^"]*)"/.exec(card.innerHTML);
      if (!m) violations.push({ phase, rule: "cancel-not-delegated", detail: "pending 结果卡片上没有 data-cancel 按钮" });
      else {
        clickHandlers.forEach((fn) => guard("点击取消", () => fn({ target: { closest: (sel) => (sel === "button[data-cancel]" ? { getAttribute: () => decodeEntities(m[1]) } : null) } })));
        const cancel = calls.filter((c) => c.key === "/api/tasks/cancel").pop();
        if (!cancel || JSON.parse(cancel.body).task_id !== ownID) violations.push({ phase, rule: "cancel-roundtrip", detail: "取消请求的 task_id 与下发时不一致" });
      }
    }

    // ---- 取消被 Relay 拒绝(第五轮第三十九批):卡片还挂着「执行中」,点了取消不能没有下文 ----
    setPhase("cancel-refused");
    routes.set("/api/tasks/cancel", { __status: 404, error: "agent " + TAG("boomCancelErr") + " 不在线" });
    {
      const stream2 = byId("result-stream");
      const card2 = stream2.children.find((c) => c.id === "result-" + ownID);
      const m2 = card2 && /data-cancel="([^"]*)"/.exec(card2.innerHTML);
      if (!m2) violations.push({ phase, rule: "harness", detail: "执行中的卡片不见了,没法点取消" });
      else (stream2._listeners.click || []).forEach((fn) => guard("点击取消(被拒)", () => fn({ target: { closest: (sel) => (sel === "button[data-cancel]" ? { getAttribute: () => decodeEntities(m2[1]) } : null) } })));
    }
    await flush();
    {
      const said = calls.filter((c) => c.phase === "cancel-refused" && c.alert).map((c) => c.alert);
      if (!said.includes("取消失败: agent " + TAG("boomCancelErr") + " 不在线")) {
        violations.push({ phase, rule: "cancel-refused", detail: "Relay 拒绝取消(404)之后页面上没有提示: " + JSON.stringify(said) });
      }
    }
    routes.delete("/api/tasks/cancel");

    setPhase("sse-progress-result");
    sources[0].emit("task_progress", { task_id: ownID, step: TAG("boomStep"), message: BRK("boomMsg"), percent: BRK("boomPct") });
    sources[0].emit("task_result", {
      task_id: ownID, success: true, duration_ms: TAG("boomDur"), stdout: TAG("boomOut"),
      data: { image: BRK("boomImgAttr") + '"', screenshot: JS("boomImgJs"), bytes: TAG("boomBytes"), content_b64: b64("hello <b>"), steps: [{ x: TAG("boomStepItem") }] },
    });
    await flush();
  }

  // ---- 别处提交的任务:两条进度事件让任意 task_id 走到带取消按钮的进度分支 ----
  setPhase("foreign-progress");
  const forged = "x" + TAG("boomForgedId") + "') ; boomOnclick(); //";
  sources[0].emit("task_progress", { task_id: forged, step: "s", message: "m", percent: 1 });
  sources[0].emit("task_progress", { task_id: forged, step: "s2", message: BRK("boomForgedMsg"), percent: 50 });
  sources[0].emit("task_result", { task_id: forged, success: false, error: TAG("boomForgedErr") });
  await flush();
  // 别处提交的任务:进度 → 结果,全程是一张正常的卡片(进度带取消按钮,结果是失败态)
  expectCard("result-" + forged, "✗ 失败");

  // ---- 实时输出:step=stdout 的进度帧是 stdout 块(不是进度文案),累加进执行中卡片的输出框 ----
  setPhase("sse-stdout");
  const liveID = "t-live" + TAG("boomLiveId") + "') ; boomOnclick(); //";
  sources[0].emit("task_progress", { task_id: liveID, step: "stdout", message: "line-1\n" + TAG("boomLiveOut") + "\n" });
  sources[0].emit("task_progress", { task_id: liveID, step: "stdout", message: BRK("boomLiveBrk") + "\nline-3" });
  sources[0].emit("task_progress", { task_id: liveID, step: "stdout", message: { not: "a string" } }); // 形状不对:忽略
  sources[0].emit("task_progress", { task_id: liveID, step: "stdout" }); // 没有 message:忽略
  sources[0].emit("task_progress", { task_id: liveID, step: "run", message: "安装中", percent: 50 });
  await flush();
  {
    const card = byId("result-" + liveID);
    if (!card) violations.push({ phase, rule: "card", detail: "实时输出的块没有建出卡片" });
    else {
      if (!card.innerHTML.includes("line-1") || !card.innerHTML.includes("line-3")) {
        violations.push({ phase, rule: "live-output", detail: "实时输出没有累加(后一块把前一块冲掉了): " + card.innerHTML.slice(0, 120) });
      }
      if (!card.innerHTML.includes("安装中")) {
        violations.push({ phase, rule: "live-output", detail: "有实时输出时进度文案不见了" });
      }
      if (!/data-cancel="/.test(card.innerHTML)) {
        violations.push({ phase, rule: "live-output", detail: "有实时输出的执行中卡片没有取消按钮" });
      }
    }
  }
  // 很长的输出:只留最后一段,并说明截掉了多少;结果到了以后显示完整结果
  const big = "0123456789abcdef".repeat(5000); // 80000 个字符
  sources[0].emit("task_progress", { task_id: liveID, step: "stdout", message: big });
  await flush();
  {
    const card = byId("result-" + liveID);
    if (card) {
      const live = (card.__data && card.__data.live) || "";
      if (live.length > 32 * 1024) violations.push({ phase, rule: "live-output", detail: "实时输出缓冲没有上限: " + live.length });
      if (!card.innerHTML.includes("已省略")) violations.push({ phase, rule: "live-output", detail: "超长实时输出没有说明前面被截掉" });
      if (!card.innerHTML.includes(big.slice(-40))) violations.push({ phase, rule: "live-output", detail: "截断后留下的不是最后一段" });
    }
  }
  sources[0].emit("task_result", { task_id: liveID, success: true, stdout: "line-1\nline-3\n" + big });
  await flush();
  expectCard("result-" + liveID, "✓ 成功");
  if (byId("result-" + liveID).innerHTML.includes("已省略")) {
    violations.push({ phase, rule: "live-output", detail: "结果到了之后还在显示截断的实时输出,而不是完整结果" });
  }

  // ---- CLIXML:PowerShell 把报错 / 进度序列化成 #< CLIXML 块(每行报错一个 <S>,进度是 <Obj>) ----
  // 结果与实时输出里都要还原成文本:进度丢掉、报错行留下,内容照样转义。此前原样显示整块 XML。
  // 块里的文本是 XML 转义过的(真实数据如此),所以恶意载荷先按 XML 转义再放进去。
  setPhase("clixml");
  const xmlID = "t-clixml";
  const X = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
  sources[0].emit("task_progress", {
    task_id: xmlID, step: "stdout",
    message: "out-1\n#< CLIXML\r\n<Objs><Obj S=\"progress\"><AV>" + X(TAG("boomClixmlProgress")) + "</AV></Obj><S S=\"Error\">failed: " + X(BRK("boomClixmlErr") + " <b>") + "</S></Objs>\nafter\n",
  });
  await flush();
  {
    const card = byId("result-" + xmlID);
    const html = card ? card.innerHTML : "";
    if (!html.includes("out-1") || !html.includes("failed: ") || !html.includes("&lt;b&gt;") || !html.includes("after")) {
      violations.push({ phase, rule: "clixml", detail: "实时输出里的 CLIXML 块没有还原成文本: " + html.slice(0, 160) });
    }
    if (html.includes("&lt;Objs") || html.includes("#&lt; CLIXML") || html.includes("boomClixmlProgress")) {
      violations.push({ phase, rule: "clixml", detail: "进度对象 / XML 壳应被清掉: " + html.slice(0, 160) });
    }
  }
  sources[0].emit("task_result", {
    task_id: xmlID, success: false, exit_code: 1, error: "exit exit status 1",
    stdout: "#< CLIXML\r\n<Objs><S S=\"Error\">out " + X(TAG("boomClixmlOut")) + "</S></Objs>",
    stderr: "#< CLIXML\r\n<Objs><S S=\"Error\">Get-Content : 找不到路径 " + X(SVG("boomClixmlStderr")) + "</S></Objs>",
  });
  await flush();
  {
    const card = byId("result-" + xmlID);
    const html = card ? card.innerHTML : "";
    if (!html.includes("Get-Content : 找不到路径") || !html.includes("out &lt;img") || html.includes("#&lt; CLIXML") || html.includes("&lt;Objs")) {
      violations.push({ phase, rule: "clixml", detail: "结果里的 CLIXML 块没有还原成文本(失败原因看不到): " + html.slice(0, 160) });
    }
  }

  // ---- file(读)任务的结果:文件内容按字节解(第五轮第三十九批)。此前 atob 的二进制串直接当文本,中文是 ç¬¬äº 这样的乱码 ----
  setPhase("file-text");
  {
    const utf8 = "第一行 <b>&" + String.fromCharCode(10) + "第二行" + String.fromCharCode(10);
    sources[0].emit("task_result", { task_id: "t-filetext", success: true, data: { content_b64: b64(utf8), bytes: Buffer.byteLength(utf8) } });
    // UTF-16LE 带 BOM(PowerShell 5.1 的 > / Out-File 默认写这个)
    const u16 = Buffer.concat([Buffer.from([0xff, 0xfe]), Buffer.from("简体中文", "utf16le")]).toString("base64");
    sources[0].emit("task_result", { task_id: "t-filetext16", success: true, data: { content_b64: u16 } });
    // 纯 ASCII:原样
    sources[0].emit("task_result", { task_id: "t-filetextascii", success: true, data: { content_b64: b64("hello <b>") } });
    // GBK、不带 BOM(中文 Windows 上 Set-Content / Out-File -Encoding Default / cmd 的重定向写出来的样子)
    sources[0].emit("task_result", { task_id: "t-filetextgbk", success: true, data: { content_b64: Buffer.from("bcf2cce5d6d0cec4", "hex").toString("base64") } });
    await flush();
    for (const [cid, needle] of [["result-t-filetext", "第一行 <b>&"], ["result-t-filetext16", "简体中文"], ["result-t-filetextascii", "hello <b>"], ["result-t-filetextgbk", "简体中文"]]) {
      const card = byId(cid);
      if (!card) { violations.push({ phase, rule: "file-text", detail: cid + " 没有建出卡片" }); continue; }
      const text = decodeEntities(card.innerHTML);
      if (!text.includes(needle)) violations.push({ phase, rule: "file-text", detail: cid + " 里的文件内容不是原文(应有 " + JSON.stringify(needle) + "): " + JSON.stringify(text.slice(text.indexOf("bytes)"), text.indexOf("bytes)") + 70)) });
    }
  }

  // ---- 选中一个 capabilities 为 null 的 Agent:任务表单照样要出来 ----
  setPhase("null-caps");
  routes.set("/api/agents", { agents: [EVIL_AGENT, { agent_id: "agent-nullcaps", hostname: "n", capabilities: null }] });
  guard("refreshAgents", () => sandbox.__loadTasks && null);
  sources[0].emit("agent_online", { agent_id: "agent-nullcaps", hostname: "n", capabilities: null });
  const nullItem = byId("agent-list").children.find((c) => c.innerHTML.includes("agent-nullcaps"));
  if (!nullItem) violations.push({ phase, rule: "harness", detail: "capabilities 为 null 的 Agent 没进列表" });
  else {
    guard("点击 capabilities=null 的 Agent", () => nullItem.onclick());
    const host = byId("task-form-host");
    if (!host.innerHTML.includes("task-type")) violations.push({ phase, rule: "null-caps", detail: "capabilities 为 null 时任务表单没有渲染出来" });
  }

  // ---- 大文件传输进度 / 完成(Agent 上报) ----
  setPhase("xfer");
  sources[0].emit("file_xfer_progress", { percent: BRK("boomXferPct"), bytes_done: "x", total: "y", speed_bps: "z" });
  sources[0].emit("file_xfer_complete", { success: true, sha256_actual: TAG("boomXferSha") });
  sources[0].emit("file_xfer_complete", { success: false, error: TAG("boomXferErr") });
  sources[0].emit("file_xfer_progress", "{oops");

  // ---- 交互式终端:打开 + Enter / 发送 + 输入被拒 + 退出码 ----
  setPhase("shell");
  routes.set("/api/shell/open", { session_id: "sess" + TAG("boomSess") });
  routes.set("/api/shell/input", {});
  routes.set("/api/shell/close", {});
  guard("__openShell", () => sandbox.__openShell());
  await flush();
  {
    const input = byId("shell-input"), send = byId("shell-send");
    const sent = () => calls.filter((c) => c.phase === "shell" && c.key === "/api/shell/input" && c.method === "POST")
      .map((c) => Buffer.from(JSON.parse(c.body).data_b64, "base64").toString("utf8"));
    if (!input || !send) violations.push({ phase, rule: "harness", detail: "终端的输入框 / 发送按钮没有建出来" });
    else {
      // Enter:发「输入框里的内容 + 换行」。此前是输入框上的内联 onkeydown,只发文本不带换行——按了 Enter 命令不执行,
      // 下一条命令粘在同一行上(第五轮第三十九批,真机量的)。内联属性在这个桩里触发不了,所以顺带要求事件是挂上去的。
      const keydowns = (input._listeners.keydown || []);
      if (!keydowns.length) violations.push({ phase, rule: "shell-enter", detail: "输入框上没有 keydown 监听(Enter 发送靠的是内联属性:真机量到只发文本不带换行,命令不执行)" });
      input.value = "Write-Output " + TAG("boomShellIn");
      keydowns.forEach((fn) => guard("Enter", () => fn({ key: "Enter", preventDefault() {} })));
      {
        const got = sent().pop();
        if (!got || !/[^\n]\n$/.test(got)) violations.push({ phase, rule: "shell-enter", detail: "Enter 发出去的不是「内容 + 换行」: " + JSON.stringify(got) });
        if (input.value !== "") violations.push({ phase, rule: "shell-enter", detail: "Enter 之后输入框没有清空" });
      }
      // 不是 Enter 的按键不发送
      { const n = sent().length; keydowns.forEach((fn) => guard("a", () => fn({ key: "a", preventDefault() {} }))); if (sent().length !== n) violations.push({ phase, rule: "shell-enter", detail: "普通按键也发送了" }); }
      // 「发送」按钮:同一个函数;空输入发一个换行
      const sendClicks = (send._listeners.click || []);
      if (!sendClicks.length) violations.push({ phase, rule: "harness", detail: "「发送」按钮上没有 click 监听" });
      input.value = "";
      sendClicks.forEach((fn) => guard("发送(空)", () => fn()));
      { const got = sent().pop(); if (got !== "\n") violations.push({ phase, rule: "shell-send", detail: "空输入点「发送」应发一个换行: " + JSON.stringify(got) }); }
      // 关闭按钮
      const closeBtn = byId("shell-close");
      if (!closeBtn || !(closeBtn._listeners.click || []).length) violations.push({ phase, rule: "harness", detail: "「关闭」按钮上没有 click 监听" });
      // Relay 拒绝这条输入(命令策略拦截 403):终端里要说明原因
      routes.set("/api/shell/input", { __status: 403, error: "命令命中安全策略拦截: " + TAG("boomShellBlock") });
      { const n = sent().length; input.value = "Format-Volume D"; keydowns.forEach((fn) => guard("Enter(被拒)", () => fn({ key: "Enter", preventDefault() {} }))); if (sent().length === n) violations.push({ phase, rule: "harness", detail: "被拒的那次输入没有发出去" }); }
      await flush();
      {
        const content = byId("shell-content");
        const notices = (content ? content.children : []).filter((c) => typeof c._text === "string" && c._text.includes("发送失败")).map((c) => c._text);
        if (!notices.length) violations.push({ phase, rule: "shell-refused", detail: "Relay 拒绝输入(403)之后终端里没有「发送失败」的说明" });
        else if (!notices.includes("[发送失败: 命令命中安全策略拦截: " + TAG("boomShellBlock") + "]")) violations.push({ phase, rule: "shell-refused", detail: "说明里不是 Relay 给的原因: " + JSON.stringify(notices) });
      }
      // 网络错误也一样要说明
      routes.set("/api/shell/input", () => { throw new Error("boom net " + TAG("boomShellNet")); });
      { keydowns.forEach((fn) => guard("Enter(网络错误)", () => fn({ key: "Enter", preventDefault() {} }))); }
      await flush();
      {
        const content = byId("shell-content");
        const notices = (content ? content.children : []).filter((c) => typeof c._text === "string" && c._text.includes("发送失败: boom net")).map((c) => c._text);
        if (!notices.length) violations.push({ phase, rule: "shell-refused", detail: "输入遇到网络错误之后终端里没有说明" });
      }
      routes.set("/api/shell/input", {});
    }
  }
  sources[0].emit("shell_output", { exit: true, exit_code: TAG("boomExit") });
  sources[0].emit("shell_output", { data_b64: b64(TAG("boomShellOut")) });
  sources[0].emit("shell_close", {});
  await flush();

  // ---- 上传:进度与成功响应 ----
  setPhase("upload");
  byId("xfer-upload-path").value = "C:\\tmp\\f.txt";
  byId("xfer-file-input").files = [{ name: "f.txt" }];
  guard("__uploadFile", () => sandbox.__uploadFile());
  const xhr = lastXHR;
  if (!xhr) violations.push({ phase, rule: "harness", detail: "上传没有发起 XHR" });
  else {
    guard("上传进度", () => xhr.upload.onprogress({ lengthComputable: true, loaded: 1, total: 2 }));
    xhr.status = 200;
    xhr.responseText = JSON.stringify({ bytes: TAG("boomUpBytes"), sha256: TAG("boomUpSha") });
    guard("上传成功响应", () => xhr.onload());
    xhr.responseText = "<not json";
    guard("上传成功但响应不是 JSON", () => xhr.onload());
  }

  // ---- 下载文件:Relay 的下载路由只认 POST,要走隐藏表单(第五轮第三十七批;此前 <a href> 发的是 GET → Relay 回 405、下载被取消) ----
  setPhase("download");
  byId("xfer-download-path").value = "C:\\tmp\\报表.pdf";
  {
    const submitsBefore = formSubmits.length, clicksBefore = clicks.length, timeoutsBefore = timeouts.length;
    guard("__downloadFile", () => sandbox.__downloadFile());
    const f = formSubmits[submitsBefore];
    const frame = byId("xfer-dl-frame");
    if (!f) violations.push({ phase, rule: "harness", detail: "下载没有提交表单(还在用 <a href> 发 GET?Relay 的下载路由只认 POST)" });
    else {
      const u = new URL(f.action, "http://relay.example");
      if (f.method !== "post") violations.push({ phase, rule: "xfer-download-method", detail: "下载表单的 method 是 " + JSON.stringify(f.method) + "(应为 post)" });
      if (u.pathname !== "/api/transfer/download" || u.searchParams.get("path") !== "C:\\tmp\\报表.pdf" || !/^xfer-\d+$/.test(u.searchParams.get("transfer_id") || ""))
        violations.push({ phase, rule: "xfer-download-url", detail: "下载表单的地址不对: " + f.action });
      if (!frame || f.target !== "xfer-dl-frame") violations.push({ phase, rule: "xfer-download-target", detail: "下载表单没有指向隐藏 iframe(xfer-dl-frame)" });
    }
    if (clicks.length !== clicksBefore) violations.push({ phase, rule: "xfer-download-get", detail: "下载点了隐藏 <a>(那是 GET,Relay 一律回 405、Chromium 把这个下载取消)" });
    // Relay 拒绝:iframe 里载入 JSON 报错 → load → 这里显示原因(转义);之后定时器不能再翻成「已交给浏览器」
    if (frame) {
      frame.contentDocument = { body: { innerText: JSON.stringify({ error: "agent 拒绝: " + TAG("boomDlReason") }) } };
      guard("下载被拒", () => (frame._listeners.load || []).forEach((fn) => fn()));
      const refusedHtml = byId("xfer-progress").innerHTML;
      if (!/下载失败/.test(refusedHtml)) violations.push({ phase, rule: "xfer-download-refused", detail: "Relay 拒绝时没有显示失败: " + refusedHtml });
      // Relay 给的原因要原样出现(转义后的;没转义的那种由下面的属性级解析另外报):写死一句「被拒绝了」不算
      if (!decodeEntities(refusedHtml).includes("agent 拒绝: " + TAG("boomDlReason"))) violations.push({ phase, rule: "xfer-download-reason", detail: "Relay 拒绝的原因没有出现在提示里: " + refusedHtml });
      runTimeoutsFrom(timeoutsBefore);
      if (/已交给浏览器/.test(byId("xfer-progress").innerHTML)) violations.push({ phase, rule: "xfer-download-flip", detail: "已经被拒,定时器又把提示翻成「已交给浏览器」" });
      // 应答不是 JSON(网关的 HTML 错误页):也要显示(转义后的前 200 字),不翻成成功
      frame.contentDocument = { body: { innerText: "<html>" + TAG("boomDlHtml") } };
      guard("下载拿到非 JSON 应答", () => (frame._listeners.load || []).forEach((fn) => fn()));
      const nonJsonHtml = byId("xfer-progress").innerHTML;
      if (!/下载失败/.test(nonJsonHtml)) violations.push({ phase, rule: "xfer-download-nonjson", detail: "iframe 里不是 JSON 时没有显示失败: " + nonJsonHtml });
      if (!decodeEntities(nonJsonHtml).includes(TAG("boomDlHtml"))) violations.push({ phase, rule: "xfer-download-nonjson-text", detail: "非 JSON 应答的文字没有(转义后)出现在提示里: " + nonJsonHtml });
    }
    // 顺利下载:iframe 不导航(只有刚插进页面时的 about:blank)→ 定时器之后给「已交给浏览器」
    {
      const t2 = timeouts.length;
      byId("xfer-progress").innerHTML = "";
      guard("__downloadFile 再次", () => sandbox.__downloadFile());
      if (frame) guard("初始 about:blank 的 load", () => { frame.contentDocument = null; (frame._listeners.load || []).forEach((fn) => fn()); });
      runTimeoutsFrom(t2);
      const html = byId("xfer-progress").innerHTML;
      if (!/已交给浏览器/.test(html)) violations.push({ phase, rule: "xfer-download-started", detail: "下载交给浏览器之后没有提示: " + html });
      if (/下载失败/.test(html)) violations.push({ phase, rule: "xfer-download-blank", detail: "iframe 还是空白就报失败: " + html });
      if (formSubmits.length !== submitsBefore + 2) violations.push({ phase, rule: "harness", detail: "两次下载应提交两次表单,实际 " + (formSubmits.length - submitsBefore) });
    }
  }

  // ---- 批量分发进度 ----
  setPhase("batch");
  byId("batch-tag").value = "web";
  byId("batch-cmd").value = "whoami";
  routes.set("/api/batch", { batch_id: "b-1", total: 2 });
  routes.set("/api/batch/b-1", {
    status: "finished", total: 2, done: 2, succeeded: 1, failed: 1, pending: 0, percent: 100, elapsed_ms: 1234,
    states: [
      { AgentID: TAG("boomBatchAgent"), Status: TAG("boomBatchStatus"), Error: BRK("boomBatchErr"), Attempt: 2 },
      { AgentID: null, Status: null, Error: null },
    ],
  });
  guard("__submitBatch", () => sandbox.__submitBatch());
  await flush();

  // ---- 任务历史 + 行详情 ----
  setPhase("history");
  routes.set("/api/tasks", {
    total: 4, count: 4,
    tasks: [
      { created_at: NOW, status: TAG("boomStatus"), request: { task_id: "t-1", type: "powershell", agent_id: "a", payload: { command: TAG("boomPayload") } } },
      { created_at: NOW, status: "completed", request: {} },
      {},
      { created_at: NOW, status: "completed", request: { task_id: "t-file", type: "file", agent_id: "a", payload: { op: "download", path: "x.txt" } } },
    ],
  });
  // file(读)任务的结果:内容与结果卡片同一条解码规则(第五轮第三十九批)
  routes.set("/api/tasks/t-file", { task: {}, result: { success: true, data: { content_b64: b64("第一行" + String.fromCharCode(10) + "第二行 <b>&" + String.fromCharCode(10)), bytes: 30 } } });
  routes.set("/api/tasks/t-1", {
    task: {},
    result: {
      success: true, duration_ms: TAG("boomDetailDur"), exit_code: TAG("boomDetailExit"),
      data: { bytes: TAG("boomDetailBytes"), image: BRK("boomDetailImg") + '"', screenshot: JS("boomDetailImgJs") },
    },
  });
  guard("__loadTasks", () => sandbox.__loadTasks(0));
  await flush();
  const rows = byId("hist-tbody").children.slice();
  if (!rows.length) violations.push({ phase, rule: "harness", detail: "任务历史没有渲染出行" });
  else {
    // 逐行点开(同时点开多行会互相收起);每次点击后等详情请求落地
    for (let i = 0; i < rows.length; i++) {
      const tr = rows[i];
      if (typeof tr.onclick !== "function") { violations.push({ phase, rule: "harness", detail: "历史行 " + i + " 不可点击" }); continue; }
      guard("展开历史行 " + i, () => tr.onclick());
      await flush();
      const open = byId("hist-detail-row");
      if (i === 0 && open && open.children.length && open.children[0].innerHTML.includes("加载结果中")) {
        violations.push({ phase, rule: "harness", detail: "任务详情没有渲染出来(停在「加载结果中」)" });
      }
      if (i === 3) {
        const txt = open && open.children.length ? decodeEntities(open.children[0].innerHTML) : "";
        if (!txt.includes("第二行 <b>&")) violations.push({ phase, rule: "file-text", detail: "file(读)任务的详情里文件内容不是原文(中文乱码?): " + JSON.stringify(txt.slice(0, 200)) });
      }
    }
  }

  // ---- 审计日志 + 行详情 ----
  setPhase("audit");
  routes.set("/api/audit/query", {
    total: 1, count: 1,
    entries: [{ ts: NOW, event: TAG("boomAuditEvent"), agent_id: TAG("boomAuditAgent"), task_id: "t", operator: BRK("boomAuditOp"), detail: BRK("boomAuditDetail") }],
  });
  guard("__loadAudit", () => sandbox.__loadAudit(0));
  await flush();
  const arows = byId("audit-tbody").children.slice();
  if (!arows.length) violations.push({ phase, rule: "harness", detail: "审计日志没有渲染出行" });
  else guard("展开审计行", () => arows[0].onclick());
  await flush();

  // ---- 审计查询超过单次可翻页的上限(第五轮第三十五批):Relay 说 truncated=true 时要有提示、分页条的总数带「+」;
  //      不截断时没有提示;total 被写成带标记的串(敌意数据)时提示里只能出现转义后的文本 ----
  setPhase("audit-truncated");
  routes.set("/api/audit/query", { total: 20000, count: 1, truncated: true,
    entries: [{ ts: NOW, event: TAG("boomTruncEvent"), agent_id: "a", task_id: "t" }] });
  guard("__loadAudit(截断)", () => sandbox.__loadAudit(0));
  await flush();
  if (!byId("audit-note").innerHTML.includes("只能翻看最新的 20000 条")) {
    violations.push({ phase, rule: "harness", detail: "审计查询被截断时没有提示: " + JSON.stringify(byId("audit-note").innerHTML).slice(0, 120) });
  }
  if (!byId("audit-pageinfo").textContent.includes("共 20000+ 条")) {
    violations.push({ phase, rule: "harness", detail: "截断时分页条的总数应带「+」: " + byId("audit-pageinfo").textContent });
  }
  routes.set("/api/audit/query", { total: 7, count: 1, truncated: false, entries: [{ ts: NOW, event: "e", agent_id: "a", task_id: "t" }] });
  guard("__loadAudit(不截断)", () => sandbox.__loadAudit(0));
  await flush();
  if (byId("audit-note").innerHTML !== "") {
    violations.push({ phase, rule: "harness", detail: "没截断时不该有提示: " + byId("audit-note").innerHTML.slice(0, 120) });
  }
  if (!byId("audit-pageinfo").textContent.includes("共 7 条") || byId("audit-pageinfo").textContent.includes("+")) {
    violations.push({ phase, rule: "harness", detail: "没截断时分页条的总数不该带「+」: " + byId("audit-pageinfo").textContent });
  }
  routes.set("/api/audit/query", { total: TAG("boomTruncTotal"), count: 0, truncated: true, entries: [] });
  guard("__loadAudit(敌意 total)", () => sandbox.__loadAudit(0));
  await flush();
  if (!byId("audit-note").innerHTML.includes("&lt;img")) {
    violations.push({ phase, rule: "harness", detail: "截断提示里的 total 没有按文本转义: " + byId("audit-note").innerHTML.slice(0, 120) });
  }

  // ---- SIEM 导出(第五轮第三十六批):走 fetch 再落盘;被截断要有提示;Relay 回 4xx / 5xx 要把原因显示出来;不用 window.open ----
  setPhase("audit-export");
  byId("audit-since").value = "0s";
  byId("audit-event").value = "task_blocked";
  byId("audit-agent").value = "agent-x";
  routes.set("/api/audit/export", { __headers: { "X-Audit-Truncated": "1", "Content-Disposition": 'attachment; filename="audit-20261227-073000.ndjson"' } });
  guard("__exportAudit(截断)", () => sandbox.__exportAudit());
  await flush();
  {
    const req = calls.filter((c) => c.phase === "audit-export" && c.key.startsWith("/api/audit/export")).pop();
    if (!req) violations.push({ phase, rule: "harness", detail: "导出没有走 fetch(还在用 window.open?)" });
    else if (!/[?&]limit=20000(&|$)/.test(req.key) || !/[?&]since=0s(&|$)/.test(req.key) || !/[?&]event=task_blocked(&|$)/.test(req.key) || !/[?&]agent_id=agent-x(&|$)/.test(req.key)) {
      violations.push({ phase, rule: "harness", detail: "导出请求的参数不对(应带 limit=20000 与三个筛选条件): " + req.key });
    }
    const click = clicks.filter((c) => c.phase === "audit-export").pop();
    if (!click || click.tag !== "A" || !/^blob:/.test(click.href) || click.download !== "audit-20261227-073000.ndjson") {
      violations.push({ phase, rule: "harness", detail: "没有用 Relay 给的文件名落盘(隐藏 <a download>): " + JSON.stringify(click) });
    }
    const note = byId("audit-note").innerHTML;
    if (!note.includes("超过 20000 条")) violations.push({ phase, rule: "harness", detail: "导出被截断时没有提示: " + JSON.stringify(note).slice(0, 120) });
  }
  if (opens.some((o) => o.phase === "audit-export")) violations.push({ phase, rule: "harness", detail: "导出还在用 window.open(看不到截断头、出错时新标签页里只有 JSON)" });
  const before400 = clicks.length;
  routes.set("/api/audit/export", { __status: 400, error: "since 不认识 " + TAG("boomExportErr") + ":写成 30m / 24h / 7d" });
  guard("__exportAudit(400)", () => sandbox.__exportAudit());
  await flush();
  {
    const note = byId("audit-note").innerHTML;
    if (!note.includes("导出失败 HTTP 400") || !note.includes("&lt;img")) {
      violations.push({ phase, rule: "harness", detail: "导出失败时要显示 Relay 给的原因(按文本转义): " + JSON.stringify(note).slice(0, 160) });
    }
    if (clicks.length !== before400) violations.push({ phase, rule: "harness", detail: "导出失败时不该落盘" });
  }
  routes.set("/api/audit/export", { __headers: { "Content-Disposition": 'attachment; filename="audit-20261227-073101.ndjson"' } });
  guard("__exportAudit(正常)", () => sandbox.__exportAudit());
  await flush();
  {
    const note = byId("audit-note").innerHTML;
    if (!note.includes("已导出") || note.includes("超过")) violations.push({ phase, rule: "harness", detail: "导出成功时应提示已导出、不带截断: " + JSON.stringify(note).slice(0, 120) });
    if (clicks.length !== before400 + 1) violations.push({ phase, rule: "harness", detail: "导出成功时应落盘一次,实际新增 " + (clicks.length - before400) + " 次" });
  }

  // ---- SSE 断线重连:新连接必须带着全部监听器 ----
  setPhase("reconnect");
  sources[0].onerror();
  runTimeouts();
  await flush();
  if (sources.length < 2 || sources[1] === sources[0]) {
    violations.push({ phase, rule: "reconnect", detail: "onerror 之后没有建立新的 EventSource" });
  } else {
    const want = ["hello", "agent_online", "agent_offline", "task_progress", "task_result",
      "file_xfer_progress", "file_xfer_complete", "shell_output", "shell_close"];
    want.forEach((t) => { if (!(sources[1].listeners[t] || []).length) violations.push({ phase, rule: "reconnect", detail: "重连后的连接缺少 " + t + " 监听器(该事件从此不再更新界面)" }); });
    sources[1].emit("shell_output", { exit: true, exit_code: TAG("boomExitAfterReconnect") });
    sources[1].emit("file_xfer_progress", { percent: BRK("boomXferAfterReconnect") });
  }

  // ---- Agent 掉线:每 10 秒的轮询是兜底——应答里没有的 Agent 要从列表里拿掉(第五轮第三十九批)。
  //      此前 onlineIds 只填不用,掉线只靠 agent_offline,而那一帧被丢掉 → 页面一直显示它在线(真机:Relay 已记离线、
  //      指标面板「在线 Agent 0」,17 秒后左侧仍是「在线 Agent (1) · ● 在线」)。 ----
  setPhase("poll-prune");
  {
    const listHtml = () => byId("agent-list").innerHTML + byId("agent-list").children.map((c) => c.innerHTML).join("\n");
    const poll = (name) => { if (!intervals.length) violations.push({ phase, rule: "harness", detail: "没有捕获到轮询函数" }); else guard(name, () => intervals[0]()); };
    const select = (needle) => { const it = byId("agent-list").children.find((c) => c.innerHTML.includes(needle)); if (!it || typeof it.onclick !== "function") violations.push({ phase, rule: "harness", detail: "列表里找不到 " + needle }); else guard("选中 " + needle, () => it.onclick()); };
    routes.set("/api/agents", { agents: [EVIL_AGENT, { agent_id: "agent-nullcaps", hostname: "n", capabilities: null }] });
    poll("轮询(两个)");
    await flush();
    select("agent-nullcaps");
    routes.set("/api/agents", { agents: [EVIL_AGENT] });
    poll("轮询(只剩一个)");
    await flush();
    if (listHtml().includes("agent-nullcaps")) violations.push({ phase, rule: "poll-prune", detail: "轮询的应答里已经没有这个 Agent,列表里还留着" });
    if (!byId("task-form-host").innerHTML.includes("请先在左侧选择一个 Agent")) violations.push({ phase, rule: "poll-prune", detail: "选中的 Agent 掉线后,任务表单没有回到「请先选择 Agent」" });
    if (!listHtml().includes("agent-")) violations.push({ phase, rule: "poll-prune", detail: "还在应答里的 Agent 被一起拿掉了" });
    // 应答比事件旧:请求发出去之后、应答到之前才上线的事件,不能被这份应答抹掉;下一轮(没有新事件)才拿掉。
    // 应答晚 30ms 到(路由回一个 Promise),事件在 5ms 时到——时刻上严格晚于请求、早于应答。
    routes.set("/api/agents", () => new Promise((r) => setTimeout(() => r({ agents: [] }), 30)));
    poll("轮询(空,应答晚到)");
    await new Promise((r) => setTimeout(r, 5));
    sources[sources.length - 1].emit("agent_online", { agent_id: "agent-late", hostname: "late", capabilities: [] });
    await new Promise((r) => setTimeout(r, 80)); // 等那份晚到的应答落地
    if (!listHtml().includes("agent-late")) violations.push({ phase, rule: "poll-prune", detail: "请求之后、应答之前才上线的事件被这份应答抹掉了" });
    routes.set("/api/agents", { agents: [] });
    poll("轮询(空,再来一轮)");
    await flush();
    if (listHtml().includes("agent-late")) violations.push({ phase, rule: "poll-prune", detail: "已经不在线的 Agent 在下一轮轮询之后还留着" });
    // 出错的应答(没有 agents 数组)不能把列表清空
    routes.set("/api/agents", { agents: [EVIL_AGENT] });
    poll("轮询(恢复)");
    await flush();
    if (!listHtml().includes("agent-")) violations.push({ phase, rule: "harness", detail: "恢复之后列表是空的" });
    routes.set("/api/agents", { __status: 500, error: "boom" });
    poll("轮询(500)");
    await flush();
    if (!listHtml().includes("agent-")) violations.push({ phase, rule: "poll-prune", detail: "轮询出错(500,应答里没有 agents)时把列表清空了" });
    routes.set("/api/agents", { agents: [EVIL_AGENT] });
    poll("轮询(复位)");
  }

  await flush();
  analyze();
  finish();
}

function b64(s) { return Buffer.from(s, "utf8").toString("base64"); }

// expectCard:结果流里某张卡片必须是正常渲染(含 needle),且没有落进「整条记录 JSON」的兜底分支。
function expectCard(id, needle) {
  const card = byId(id);
  if (!card) { violations.push({ phase, rule: "card", detail: id + " 没有出现在结果流里" }); return; }
  if (card.innerHTML.includes("&quot;task_id&quot;")) {
    violations.push({ phase, rule: "card-fallback", detail: id + " 显示成了一条原始 JSON 而不是结果卡片" });
  }
  if (!card.innerHTML.includes(needle)) {
    violations.push({ phase, rule: "card", detail: id + " 里没有 " + needle + ": " + card.innerHTML.slice(0, 120) });
  }
}

// ---- 解析与判定 ----
const ALLOWED_TAGS = new Set(["div", "span", "img", "strong", "button", "pre", "input", "b", "tr", "td", "option", "label", "textarea", "select", "br"]);
const ALLOWED_ATTRS = new Set(["class", "id", "style", "src", "title", "colspan", "type", "value", "placeholder", "checked", "disabled",
  "onclick", "onkeydown", "onchange", "data-cancel", "maxlength", "autocomplete", "min", "max"]);
const STATIC_HANDLERS = new Set([
  "window.__renderFields()",
  "window.__submitTask()",
  // 终端里的内联事件属性(关闭 / 发送 / 输入框 onkeydown)第五轮第三十九批起改成了 addEventListener,不再进白名单
]);
const IMAGE_SRC = /^data:image\/(?:png|jpe?g|gif|webp|bmp);base64,[A-Za-z0-9+/=]+$/;

function inspect(where, html) {
  const bad = (rule, detail) => violations.push(Object.assign({ rule, detail }, where));
  let i = 0;
  const n = html.length;
  while (i < n) {
    const lt = html.indexOf("<", i);
    if (lt < 0) break;
    let j = lt + 1;
    if (html[j] === "/") { const e = html.indexOf(">", j); i = e < 0 ? n : e + 1; continue; }
    let k = j;
    while (k < n && /[a-zA-Z0-9]/.test(html[k])) k++;
    const tag = html.slice(j, k).toLowerCase();
    if (!tag) { i = lt + 1; continue; } // 文本里的孤立 '<'
    if (!ALLOWED_TAGS.has(tag)) bad("tag", "多出标签 <" + tag + ">: " + html.slice(lt, lt + 60));
    let a = k;
    while (a < n && html[a] !== ">") {
      if (/[\s/]/.test(html[a])) { a++; continue; }
      let s = a;
      while (a < n && !/[\s=/>]/.test(html[a])) a++;
      const name = html.slice(s, a).toLowerCase();
      let value = null, quoted = false;
      let p = a;
      while (p < n && /\s/.test(html[p])) p++;
      if (html[p] === "=") {
        p++;
        while (p < n && /\s/.test(html[p])) p++;
        if (html[p] === '"' || html[p] === "'") {
          const q = html[p];
          const e = html.indexOf(q, p + 1);
          value = html.slice(p + 1, e < 0 ? n : e);
          quoted = true;
          a = e < 0 ? n : e + 1;
        } else {
          let e = p;
          while (e < n && !/[\s>]/.test(html[e])) e++;
          value = html.slice(p, e);
          a = e;
        }
      } else {
        a = p;
      }
      if (!name) continue;
      if (!ALLOWED_ATTRS.has(name)) bad("attr", "<" + tag + "> 上多出属性 " + name + "=" + JSON.stringify(value) + ": " + html.slice(lt, lt + 80));
      if (value !== null && !quoted) bad("unquoted", "<" + tag + " " + name + "> 的值没有引号: " + html.slice(lt, lt + 80));
      if (/^on/.test(name) && !STATIC_HANDLERS.has(value)) bad("handler", "<" + tag + " " + name + "> 不是控制台自己的静态处理代码: " + JSON.stringify(value));
      if (name === "src" && !IMAGE_SRC.test(value || "")) bad("src", "<" + tag + " src> 不是内嵌位图 data URL: " + JSON.stringify((value || "").slice(0, 60)));
      if (name === "style" && /url\(|expression\(|javascript:/i.test(value || "")) bad("style", "style 里带 url( / expression( / javascript: : " + JSON.stringify(value));
      if ((name === "title" || name === "value" || name === "placeholder" || name === "data-cancel") && value === null) bad("attr", name + " 没有值");
    }
    i = a + 1;
  }
}

function analyze() {
  records.forEach((r) => inspect({ phase: r.phase, id: r.id }, r.html));
  // 取消按钮的 data-* 属性只在结果卡片上出现
  harnessErrors.forEach((e) => violations.push({ phase: "*", rule: "harness-error", detail: e }));
}

function finish() {
  const seen = new Set();
  const uniq = violations.filter((v) => { const k = v.rule + "|" + v.phase + "|" + v.id + "|" + v.detail; if (seen.has(k)) return false; seen.add(k); return true; });
  const byPhase = {};
  uniq.forEach((v) => { (byPhase[v.phase] = byPhase[v.phase] || []).push(v.rule + ": " + v.id + " — " + v.detail.slice(0, 150)); });
  const report = {
    app: process.argv[2], innerHTMLAssignments: records.length, eventSources: sources.length,
    violations: uniq.length, detail: byPhase,
  };
  // 诊断用: node console_harness.js app.js <阶段名> —— 导出该阶段每次 innerHTML 赋值的原文
  if (process.argv[3]) report.dump = records.filter((r) => r.phase === process.argv[3]).map((r) => ({ id: r.id, html: r.html.slice(0, 400) }));
  process.stdout.write(JSON.stringify(report, null, 2) + "\n");
  process.exit(uniq.length ? 1 : 0);
}

main().catch((e) => {
  process.stdout.write(JSON.stringify({ harnessFailure: String(e && e.stack || e), violations: violations }, null, 2) + "\n");
  process.exit(2);
});
