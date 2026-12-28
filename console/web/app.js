// reins 控制台前端 —— 零依赖原生 JS
//
// 状态机：
//   agents: Map<agentID, Register>  当前已知 Agent
//   selected: string|null           当前选中 Agent
//   evtSource: EventSource          SSE 订阅
(function () {
  "use strict";

  // 自动检测 base path（支持反向代理子路径如 /rmm/）
  // 页面 URL 为 https://IP/rmm/ → basePath = "/rmm"
  // 页面 URL 为 https://IP/ → basePath = ""
  var basePath = location.pathname.replace(/\/[^/]*$/, ""); // 剥掉文件名
  if (basePath === "/" || basePath === ".") basePath = "";
  function api(path) { return basePath + path; }

  const state = { agents: new Map(), selected: null, evtSource: null, seenAgentIds: [], token: "" };

  // --- Token 鉴权(Relay -token 模式下控制台必须携带;否则全部 401) ---
  // 优先级:URL ?token= 引导(用后即从地址栏抹掉)> localStorage > 401 时提示输入。
  function getToken() {
    if (state.token) return state.token;
    try { state.token = localStorage.getItem("reins_token") || ""; } catch (e) { state.token = ""; }
    return state.token;
  }
  function setToken(t) {
    state.token = t || "";
    try {
      if (state.token) localStorage.setItem("reins_token", state.token);
      else localStorage.removeItem("reins_token");
    } catch (e) { /* 隐私模式等无 localStorage 环境,仅内存态 */ }
    // 同源 cookie:EventSource(SSE)无法携带 Authorization header,服务端authorize
    // 支持 reins_token cookie 回退(UI-P3;query token 因 H4 安全红线被服务端拒绝)。
    try {
      document.cookie = "reins_token=" + encodeURIComponent(state.token) + "; path=/; SameSite=Strict";
    } catch (e) { /* 非 http(s) 环境等 */ }
  }
  (function consumeUrlToken() {
    try {
      var q = new URLSearchParams(location.search);
      var t = q.get("token");
      if (t) {
        setToken(t);
        q.delete("token");
        var rest = q.toString();
        history.replaceState(null, "", location.pathname + (rest ? "?" + rest : "") + location.hash);
      }
    } catch (e) { /* 老浏览器无 URLSearchParams,跳过 */ }
  })();

  // 统一 API 请求:自动带 Authorization;401 时提示输入 Token 后重试一次。
  // (SSE 不走这里——EventSource 由 setToken 写的同源 cookie 携带凭证。)
  async function apiFetch(path, opts) {
    opts = opts || {};
    var t = getToken();
    if (t) {
      opts.headers = Object.assign({}, opts.headers || {}, { "Authorization": "Bearer " + t });
    }
    var r = await fetch(api(path), opts);
    if (r.status === 401 && !opts.__retriedAuth) {
      var input = window.prompt("鉴权失败:请输入 Relay Token(Relay 启动时 -token 参数)");
      if (input !== null && input !== "") {
        setToken(input);
        opts.__retriedAuth = true;
        return apiFetch(path, opts);
      }
    }
    return r;
  }

  // SSE 地址:凭证由 setToken 写入的同源 cookie 自动携带(无需 query——H4 红线服务端拒绝 query token)。
  function sseURL(path) { return api(path); }

  // --- Agent 列表 ---
  // 最近一次 agent_online / agent_offline 事件到达的时刻。轮询的应答比它旧时不动列表(见 refreshAgents)。
  var lastAgentEvent = 0;
  async function refreshAgents() {
    var requestedAt = Date.now();
    try {
      const r = await apiFetch("/api/agents");
      const data = await r.json();
      // 标记：列表里没有的视为离线
      const onlineIds = new Set();
      (data.agents || []).forEach((a) => {
        if (!a || typeof a.agent_id !== "string" || !a.agent_id) return; // 坏条目不进列表
        state.agents.set(a.agent_id, a);
        onlineIds.add(a.agent_id);
      });
      // 列表里没有的 Agent 要从列表里拿掉(第五轮第三十九批)。onlineIds 此前只填不用:掉线只靠 SSE 的 agent_offline,
      // 而那一帧的 agent_id 在顶层、不在 data 里(事件处理认的是 data.agent_id),整帧被丢掉——于是 Agent 掉线之后
      // 页面一直显示它在线。真机:Relay 已记「离线」、指标面板「在线 Agent 0」,17 秒后左侧仍是「在线 Agent (1) · ● 在线」,
      // 选着它下发任务只会得到「agent 不在线」。
      // 只在应答正常(2xx 且带 agents 数组)时删:出错应答里没有 agents,照着删会把整张列表清空。
      // 这份应答发出之后才到的 agent 事件比它新:这一轮不删,否则刚上线的事件会被晚到的旧应答抹掉(下一轮才回来)。
      if (r.ok && Array.isArray(data.agents) && lastAgentEvent <= requestedAt) {
        var removedSelected = false;
        Array.from(state.agents.keys()).forEach(function (id) {
          if (onlineIds.has(id)) return;
          state.agents.delete(id);
          if (state.selected === id) removedSelected = true;
        });
        // 选中的那个掉线了:表单跟着回到「请先选择 Agent」(与 SSE 掉线事件同一处理)
        if (removedSelected) { state.selected = null; renderTaskForm(); }
      }
      renderAgentList();
      // P2：0 Agent 时显示安装引导
      var overlay = document.getElementById("setup-overlay");
      if (state.agents.size === 0 && overlay && !overlay.dataset.dismissed) {
        overlay.style.display = "flex";
        // 自动检测 Relay IP（用当前页面的 hostname）
        var relayIP = location.hostname + (location.port ? ":" + location.port : "");
        // 填充 IP 占位符(命令中仅 1 处)
        var ipEl = document.getElementById("relay-ip");
        if (ipEl) ipEl.textContent = relayIP;
        // 从 /api/bootstrap 拉取一行安装命令:安装命令已由服务端烘焙地址,
        // 直接用 bootstrap 返回的一行命令整条替换(Token 场景含 scriptblock 形式);
        // 失败时保留上面的占位命令。
        if (!state.bootstrapLoaded) {
          state.bootstrapLoaded = true;
          apiFetch("/api/bootstrap?host=" + location.hostname + "&port=" + (location.port || "7780"))
            .then(function (r) { return r.ok ? r.json() : null; })
            .then(function (info) {
              var cmdEl = document.getElementById("install-cmd");
              if (cmdEl && info && info.one_line_cmd) {
                cmdEl.textContent = info.one_line_cmd;
              } else if (cmdEl && info && info.one_line_dev_cmd) {
                cmdEl.textContent = info.one_line_dev_cmd;
              }
            })
            .catch(function () { /* dev 模式或无 Token,忽略 */ });
        }
      } else if (overlay && state.agents.size > 0) {
        overlay.style.display = "none";
      }
    } catch (e) {
      console.error("刷新 Agent 失败", e);
    }
  }

  function renderAgentList() {
    const list = document.getElementById("agent-list");
    const count = document.getElementById("agent-count");
    count.textContent = state.agents.size;
    if (state.agents.size === 0) {
      list.innerHTML = '<div class="empty">等待 Agent 上线...</div>';
      return;
    }
    list.innerHTML = "";
    state.agents.forEach((a) => {
      const div = document.createElement("div");
      div.className = "agent-item" + (state.selected === a.agent_id ? " active" : "");
      div.onclick = () => selectAgent(a.agent_id);
      // 能力名与标签都是 Agent 自报的字段,一律过 esc
      const caps = (Array.isArray(a.capabilities) ? a.capabilities : [])
        .map((c) => `<span class="cap">${esc(c)}</span>`)
        .join("");
      const tags = tagEntries(a.tags)
        .map(([k, v]) => `<span class="agent-tag">${esc(k)}=${esc(v)}</span>`)
        .join("");
      const uptime = a.online_since ? `<div class="agent-uptime">● 在线 ${fmtUptime(Date.now() - a.online_since)}</div>` : "";
      const ver = a.version ? (String(a.version).startsWith("v") ? a.version : "v" + a.version) : "?";
      div.innerHTML = `
        <div class="agent-id"><span class="status-dot"></span>${esc(a.agent_id)}</div>
        <div class="agent-meta">${esc(a.hostname || "")} · ${esc(a.os || "")} · ${esc(ver)}</div>
        ${uptime}
        <div class="caps">${caps}</div>
        ${tags ? `<div>${tags}</div>` : ""}
      `;
      list.appendChild(div);
    });
    // Agent ID datalist 供历史/审计筛选
    const dl = document.getElementById("hist-agent-list");
    if (dl) {
      const ids = new Set(Array.from(state.agents.keys()));
      (state.seenAgentIds || []).forEach((id) => ids.add(id));
      dl.innerHTML = Array.from(ids).map((id) => `<option value="${esc(id)}">`).join("");
    }
  }

  // 标签表只在是普通对象时才有条目(数组 / 字符串 / null 一律当没有)
  function tagEntries(tags) {
    if (!tags || typeof tags !== "object" || Array.isArray(tags)) return [];
    return Object.entries(tags);
  }

  // 在线时长格式化(ms → "3 分"/"2 小时 15 分"/"5 天 3 小时")
  function fmtUptime(ms) {
    if (ms < 0 || ms === undefined || ms === null) return "—";
    const min = Math.floor(ms / 60000);
    if (min < 1) return "不到 1 分钟";
    if (min < 60) return min + " 分钟";
    const h = Math.floor(min / 60);
    if (h < 24) return h + " 小时 " + (min % 60) + " 分";
    return Math.floor(h / 24) + " 天 " + (h % 24) + " 小时";
  }

  function selectAgent(id) {
    state.selected = id;
    renderAgentList();
    renderTaskForm();
  }

  // --- 任务表单（按类型动态渲染字段）---
  function renderTaskForm() {
    const host = document.getElementById("task-form-host");
    if (!state.selected) {
      host.innerHTML = '<div class="empty" id="no-agent-hint">请先在左侧选择一个 Agent</div>';
      return;
    }
    const agent = state.agents.get(state.selected);
    // 没有能力的 Agent(capabilities 为 null)也要能出表单——.includes 对 null 会抛
    const caps = agent && Array.isArray(agent.capabilities) ? agent.capabilities : [];

    host.innerHTML = `
      <div class="row">
        <div>
          <label>任务类型</label>
          <select id="task-type" onchange="window.__renderFields()">
            ${taskTypeOptions(caps)}
          </select>
        </div>
        <div>
          <label>超时(秒)</label>
          <input id="task-timeout" type="number" value="30" min="1" max="600">
        </div>
      </div>
      <div id="task-fields"></div>
      <div style="margin-top:16px">
        <button onclick="window.__submitTask()">下发任务</button>
        <span class="hint">目标 Agent: <strong>${esc(state.selected)}</strong></span>
      </div>
    `;
    window.__renderFields();
  }

  function taskTypeOptions(caps) {
    const all = ["powershell", "script", "file", "screenshot", "browse", "guiclick"];
    // 优先显示该 Agent 支持的，其余也允许（可能 Agent 后续注册）
    return all
      .map((t) => {
        const supported = caps.includes(t);
        return `<option value="${t}"${supported ? "" : " disabled"}>${t}${supported ? "" : " (不支持)"}</option>`;
      })
      .join("");
  }

  window.__renderFields = function () {
    const type = document.getElementById("task-type").value;
    const f = document.getElementById("task-fields");
    f.innerHTML = fieldsHTML(type);
  };

  function fieldsHTML(type) {
    switch (type) {
      case "powershell":
        return `<label>PowerShell 命令</label><textarea id="f-command" placeholder="Write-Output &#39;hello&#39;">Get-Process | Select-Object Name,Id -First 5</textarea>`;
      case "script":
        return `<div class="row"><div><label>语言</label><select id="f-lang"><option value="ps1">ps1</option><option value="bat">bat</option></select></div></div>
          <label>脚本内容</label><textarea id="f-content" placeholder="Write-Output &#39;脚本内容&#39;">Write-Output "脚本测试"</textarea>`;
      case "file":
        return `<div class="row"><div><label>操作</label><select id="f-op"><option value="download">download (读)</option><option value="upload">upload (写)</option></select></div></div>
          <label>目标路径(绝对路径)</label><input id="f-path" placeholder="C:\\\\Users\\\\test.txt">
          <label>内容(base64，仅 upload)</label><textarea id="f-contentb64" placeholder="upload 时填"></textarea>`;
      case "screenshot":
        return `<div class="row"><div><label>目标(进程名/标题)</label><input id="f-target" placeholder="留空=全屏"></div></div>
          <label><input type="checkbox" id="f-full"> 强制全屏</label>
          <label><input type="checkbox" id="f-activate" checked> 截图前激活窗口</label>`;
      case "browse":
        return `<label>URL</label><input id="f-url" placeholder="https://example.com">
          <label>动作(JSON 数组)</label><textarea id="f-actions" placeholder='[{"op":"screenshot"}]'>[{"op":"screenshot"}]</textarea>`;
      case "guiclick":
        return `<div class="row"><div><label>目标窗口(进程名/标题)</label><input id="f-target" placeholder="留空=全屏"></div>
          <div><label>最大步数</label><input id="f-maxsteps" type="number" value="5" min="1" max="20"></div></div>
          <label>意图(自然语言)</label><textarea id="f-intent" placeholder="点击登录按钮">点击登录按钮</textarea>`;
      default:
        return "";
    }
  }

  // --- 任务下发 ---
  window.__submitTask = async function () {
    if (!state.selected) return;
    const type = document.getElementById("task-type").value;
    const timeout = parseInt(document.getElementById("task-timeout").value, 10) || 30;
    const payload = buildPayload(type);
    if (payload === null) return;

    const taskId = "t-" + Date.now() + "-" + Math.random().toString(36).slice(2, 6);
    const body = { task_id: taskId, type, agent_id: state.selected, payload, timeout };
    try {
      const r = await apiFetch("/api/tasks", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      const data = await r.json();
      if (r.ok) {
        // 结果 / 进度事件可能比这次 POST 的响应先到(局域网里的 Agent 回得很快,真实浏览器里
        // 量到过 337ms 对 356ms):卡片已经被事件建出来就不再加,否则同一任务两张卡片,
        // 那张「执行中」的永远留着。
        if (!document.getElementById("result-" + taskId)) {
          appendResult({ pending: true, task_id: taskId, type, ts: Date.now() });
        }
      } else {
        alert("下发失败: " + (data.error || r.status));
      }
    } catch (e) {
      alert("下发异常: " + e.message);
    }
  };

  function buildPayload(type) {
    const val = (id) => (document.getElementById(id) || {}).value || "";
    const chk = (id) => (document.getElementById(id) || {}).checked;
    switch (type) {
      case "powershell":
        return { command: val("f-command") };
      case "script":
        return { lang: val("f-lang"), content: val("f-content") };
      case "file":
        return { op: val("f-op"), path: val("f-path"), content_b64: val("f-contentb64") };
      case "screenshot":
        return { target: val("f-target"), full: chk("f-full"), activate: chk("f-activate") };
      case "browse":
        try {
          return { url: val("f-url"), actions: JSON.parse(val("f-actions") || "[]") };
        } catch (e) {
          alert("actions JSON 解析失败: " + e.message);
          return null;
        }
      case "guiclick":
        return {
          intent: val("f-intent"),
          target: val("f-target"),
          max_steps: parseInt(val("f-maxsteps"), 10) || 5,
        };
      default:
        return {};
    }
  }

  // --- SSE 订阅（D6: 加自动重连）---
  // 全部监听器都挂在 subscribeSSE 里:重连会新建 EventSource,只挂在第一个连接上的监听器
  // 在第一次重连之后就再也收不到事件(终端输出 / 传输进度此前就是这样悄悄停掉的)。
  function subscribeSSE() {
    if (state.evtSource) state.evtSource.close();
    const es = new EventSource(sseURL("/api/events"));
    state.evtSource = es;
    es.addEventListener("hello", () => {
      document.getElementById("relay-info").textContent = "Relay: 已连接 ✓";
      // 重连后补拉近期任务结果（防丢事件）
      fetchRecentResults();
    });
    es.addEventListener("agent_online", (e) => {
      const data = eventData(e);
      if (!data || typeof data.agent_id !== "string" || !data.agent_id) return;
      state.agents.set(data.agent_id, data);
      lastAgentEvent = Date.now();
      renderAgentList();
    });
    es.addEventListener("agent_offline", (e) => {
      // agent_id 从帧的顶层或 data 里取(第五轮第三十九批):Relay 的 agent_offline 没有 data,agent_id 在顶层;
      // 此前只认 data.agent_id,这一帧整帧被丢掉,列表里的 Agent 从不因掉线而消失。
      const id = eventAgentID(e);
      if (!id) return;
      lastAgentEvent = Date.now();
      state.agents.delete(id);
      if (state.selected === id) { state.selected = null; renderTaskForm(); }
      renderAgentList();
    });
    es.addEventListener("task_progress", (e) => {
      const data = eventData(e);
      if (!data || typeof data.task_id !== "string" || !data.task_id) return;
      if (data.step === "stdout") {
        // 实时输出:powershell / script 任务的 stdout 按块推上来,不是进度文案
        appendLiveOutput(data.task_id, typeof data.message === "string" ? data.message : "");
        return;
      }
      updatePending(data.task_id, { progress: data });
    });
    es.addEventListener("task_result", (e) => {
      const data = eventData(e);
      if (!data || typeof data.task_id !== "string" || !data.task_id) return;
      updatePending(data.task_id, { result: data });
      // 任务历史/审计页打开时实时跟进
      maybeRefreshTables();
    });
    // J3 大文件传输进度 / H5 终端输出(Agent 经 Relay 推来的事件)
    es.addEventListener("file_xfer_progress", onXferProgress);
    es.addEventListener("file_xfer_complete", onXferComplete);
    es.addEventListener("shell_output", onShellOutput);
    es.addEventListener("shell_close", onShellClose);
    // D6 P2-4 修复：onerror 检测连接关闭后主动重连
    es.onerror = () => {
      document.getElementById("relay-info").textContent = "Relay: 连接断开，3s 后重连...";
      es.close();
      setTimeout(subscribeSSE, 3000);
    };
  }

  // D6：重连后补拉近期任务结果（防 SSE 丢事件）
  async function fetchRecentResults() {
    try {
      const r = await apiFetch("/api/tasks?limit=10");
      const data = await r.json();
      (data.tasks || []).forEach((t) => {
        const id = t && t.request && t.request.task_id;
        if (!id || typeof id !== "string") return;
        if (t.status === "completed" || t.status === "failed") {
          updatePending(id, { result: { task_id: id, success: t.status === "completed" } });
        }
      });
    } catch (e) {}
  }

  // D6：取消任务
  window.__cancelTask = async function (taskId) {
    if (!taskId) return;
    if (!confirm("确认取消任务 " + taskId + "？")) return;
    const agentID = state.selected || "";
    try {
      const r = await apiFetch("/api/tasks/cancel", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ task_id: taskId, agent_id: agentID, reason: "用户手动取消" }),
      });
      // Relay 拒绝了(任务已不在 / Agent 不在线 404、转发失败 502 …)要说出来。此前不看应答:卡片还挂着「执行中」,
      // 点了取消却什么都不发生(第五轮第三十九批,真机:Agent 掉线后点取消,Relay 回 404,页面上没有一句话)
      if (!r.ok) {
        var j = await r.json().catch(() => null);
        alert("取消失败: " + (j && j.error ? String(j.error) : "HTTP " + r.status));
      }
    } catch (e) {
      alert("取消失败: " + e.message);
    }
  };

  // D6：metrics 面板轮询
  async function refreshMetrics() {
    try {
      const r = await apiFetch("/api/metrics");
      const m = await r.json();
      const el = document.getElementById("metrics-panel");
      if (el) {
        // 指标是 Relay 自己算的数;仍按数字格式化,不让任何字段原样进 HTML
        el.innerHTML = `
          <div class="metric"><span class="metric-label">在线 Agent</span><span class="metric-value">${num(m.agents_online)}</span></div>
          <div class="metric"><span class="metric-label">提交</span><span class="metric-value">${num(m.tasks_submitted)}</span></div>
          <div class="metric"><span class="metric-label">投递</span><span class="metric-value">${num(m.tasks_dispatched)}</span></div>
          <div class="metric"><span class="metric-label">完成</span><span class="metric-value ok">${num(m.tasks_completed)}</span></div>
          <div class="metric"><span class="metric-label">失败</span><span class="metric-value fail">${num(m.tasks_failed)}</span></div>
          <div class="metric"><span class="metric-label">拦截</span><span class="metric-value fail">${num(m.tasks_blocked)}</span></div>
          <div class="metric"><span class="metric-label">uptime</span><span class="metric-value">${num(m.uptime_seconds)}s</span></div>
          <div class="metric"><span class="metric-label">goroutines</span><span class="metric-value">${num(m.goroutines)}</span></div>
        `;
      }
    } catch (e) {}
  }

  // --- 结果流 ---
  function appendResult(item) {
    const stream = document.getElementById("result-stream");
    // 清空"暂无结果"占位
    if (stream.querySelector(".empty")) stream.innerHTML = "";
    const div = document.createElement("div");
    div.className = "result-item";
    div.id = "result-" + item.task_id;
    div.__data = item; // 后续的进度 / 实时输出 / 结果都并进这份数据;不存的话第一次追加之后原样就丢了
    div.innerHTML = renderResultHTML(item);
    stream.prepend(div);
  }

  // 实时输出:卡片只留最后 LIVE_OUTPUT_MAX 个字符(旧的丢,完整输出在结果里)。
  // 每来一块就整块重画,所以缓冲只做字符串拼接、不解析。
  const LIVE_OUTPUT_MAX = 32 * 1024;
  function appendLiveOutput(taskId, chunk) {
    if (!chunk) return;
    const div = document.getElementById("result-" + taskId);
    const data = (div && div.__data) || {};
    const total = (num(data.liveTotal, 0) | 0) + chunk.length;
    const live = (typeof data.live === "string" ? data.live : "") + chunk;
    const patch = { live: live.length > LIVE_OUTPUT_MAX ? live.slice(-LIVE_OUTPUT_MAX) : live, liveTotal: total };
    if (!div) Object.assign(patch, { task_id: taskId, ts: Date.now() });
    updatePending(taskId, patch);
    // 新内容在最下面:跟着滚到底,不然滚出可视区的那部分看不到
    const box = document.getElementById("result-" + taskId);
    const out = box && box.querySelector && box.querySelector(".live-output");
    if (out) out.scrollTop = out.scrollHeight;
  }

  function updatePending(taskId, patch) {
    const div = document.getElementById("result-" + taskId);
    if (!div) {
      // 找不到现有 pending 项(页面刷新后到达,或任务是从 CLI / 别的页面提交的),直接追加。
      // patch 原样带上:renderResultHTML 认的是 item.result / item.progress——以前把结果
      // 字段摊平进 item,落到兜底分支显示成一串 JSON,进度则整个丢掉。
      appendResult(Object.assign({ task_id: taskId, ts: Date.now() }, patch));
      return;
    }
    // 更新内容
    const existing = div.__data || {};
    Object.assign(existing, patch);
    div.__data = existing;
    div.innerHTML = renderResultHTML(existing);
  }

  // 取消按钮不带内联事件:task_id 是外部数据(Relay 只校验非空),进了 onclick 属性就是脚本
  // 注入——esc 把 ' 转成 &#39;,浏览器解码属性值后引号又回来了。Relay 的回流帧检查会拦下
  // 不属于该 Agent 的进度帧,但页面不该把自己的安全性押在上游。改成 data 属性,由
  // #result-stream 上的委托监听处理。
  function cancelButton(taskID) {
    return `<button class="cancel-btn" data-cancel="${esc(taskID)}">取消</button>`;
  }

  function renderResultHTML(item) {
    const ts = new Date(item.ts || Date.now()).toLocaleTimeString();
    if (item.result) {
      const r = item.result;
      const statusCls = r.success ? "ok" : "fail";
      let body = "";
      const stdout = cleanPS(r.stdout);
      const stderr = cleanPS(r.stderr);
      if (stdout) body += `<div class="result-stdout">${esc(stdout)}</div>`;
      if (stderr) body += `<div class="result-stdout" style="border-color:#f85149">${esc(stderr)}</div>`;
      if (r.error) body += `<div class="result-stdout" style="border-color:#f85149">错误: ${esc(r.error)}</div>`;
      // 截图/数据
      if (r.data) {
        const dataObj = typeof r.data === "string" ? safeParse(r.data) : r.data;
        if (dataObj && typeof dataObj === "object") {
          // 截图只放行内嵌位图 data URL:这是 Agent 上报的值,原样进 src 属性
          const shot = imageSrc(dataObj.image || dataObj.screenshot);
          if (shot) body += `<img class="result-img" src="${shot}">`;
          if (dataObj.content_b64) {
            let decoded;
            try { decoded = decodeB64Text(dataObj.content_b64); } catch (e) { decoded = "(base64 解码失败)"; }
            body += `<div class="result-stdout">文件内容 (${num(dataObj.bytes || decoded.length)} bytes):\n${esc(decoded)}</div>`;
          }
          if (dataObj.steps) {
            body += `<div class="result-stdout">交互步骤: ${num(stepsOf(dataObj.steps).length)}\n${esc(JSON.stringify(dataObj.steps, null, 2))}</div>`;
          }
        }
      }
      return `<span class="ts">[${ts}]</span> <strong>${esc(r.task_id)}</strong>
        <span class="${statusCls}">${r.success ? "✓ 成功" : "✗ 失败"}</span>
        ${r.duration_ms ? `<span class="ts">${num(r.duration_ms)}ms</span>` : ""}${body}`;
    }
    if (item.live != null) {
      // 执行中、已经有实时输出:进度文案(如果有)一行 + 输出框
      const p = item.progress;
      return `<span class="ts">[${ts}]</span> <strong>${esc(item.task_id)}</strong>
        <span style="color:#d29922">⏳ 执行中${item.type ? " (" + esc(item.type) + ")" : ""}…</span>
        ${p ? `<span style="color:#58a6ff">${esc(p.step)}: ${esc(p.message)} (${pct(p.percent)}%)</span>` : ""}
        ${cancelButton(item.task_id)}
        ${renderLiveOutput(item)}`;
    }
    if (item.pending) {
      return `<span class="ts">[${ts}]</span> <strong>${esc(item.task_id)}</strong>
        <span style="color:#d29922">⏳ 执行中 (${esc(item.type || "")})...</span>
        ${cancelButton(item.task_id)}`;
    }
    if (item.progress) {
      // 以卡片自己的 task_id 为准(进度帧里没有 task_id 时取消按钮仍是空操作而不是取消别的任务)
      const p = item.progress;
      const progressID = item.task_id || p.task_id;
      return `<span class="ts">[${ts}]</span> <strong>${esc(progressID)}</strong>
        <span style="color:#58a6ff">${esc(p.step)}: ${esc(p.message)} (${pct(p.percent)}%)</span>
        ${progressID ? cancelButton(progressID) : ""}`;
    }
    return `<span class="ts">[${ts}]</span> ${esc(JSON.stringify(item))}`;
  }

  // renderLiveOutput 执行中卡片的实时输出框;前面被截掉的部分说明有多少。
  function renderLiveOutput(item) {
    const live = typeof item.live === "string" ? item.live : "";
    const omitted = Math.max(0, (num(item.liveTotal, 0) | 0) - live.length);
    return `<div class="result-stdout live-output">${omitted > 0 ? `<span class="ts">…(前面 ${num(omitted)} 个字符已省略,完整输出见结果)</span>\n` : ""}${esc(cleanPS(live))}</div>`;
  }

  // cleanPS 清理 PowerShell 的 CLIXML 输出,规则同 CLI 的 filterCLIXML。PowerShell 在输出被重定向时
  // 把报错与进度记录序列化成 #< CLIXML 块:每行报错是一个 <S> 元素,进度是 <Obj>。进度丢掉、报错
  // 还原成文本行——此前原样显示整块 XML,失败原因埋在里面。块可能还没收完(实时输出),按已收到的还原。
  const CLIXML_HEADER = "#< CLIXML";
  function cleanPS(s) {
    if (s == null) return "";
    s = String(s);
    let i = s.indexOf(CLIXML_HEADER);
    if (i < 0) return s;
    let out = "";
    for (;;) {
      out += s.slice(0, i);
      s = s.slice(CLIXML_HEADER.length);
      const end = s.indexOf("</Objs>");
      if (end < 0) return out.replace(/\s+$/, "") + clixmlText(s).replace(/\s+$/, "");
      out += clixmlText(s.slice(0, end));
      s = s.slice(end + "</Objs>".length);
      i = s.indexOf(CLIXML_HEADER);
      if (i < 0) return out.replace(/\s+$/, "") + s.replace(/\s+$/, "");
    }
  }
  function clixmlText(block) {
    for (;;) {
      const m = /<Obj[\s>]/.exec(block);
      if (!m) break;
      const close = block.indexOf("</Obj>", m.index);
      block = close < 0 ? block.slice(0, m.index) : block.slice(0, m.index) + block.slice(close + "</Obj>".length);
    }
    let out = "";
    const re = /<S(?:\s[^>]*)?>([^<]*)/g;
    let m;
    while ((m = re.exec(block))) {
      const line = decodeXmlEntities(m[1]).replace(/_x000D__x000A_/g, "\n");
      if (!line) continue;
      // PowerShell 写出来的每行报错自带换行编码,直接接上;没有自带换行的另起一行
      if (out && !out.endsWith("\n")) out += "\n";
      out += line;
    }
    return out;
  }
  function decodeXmlEntities(s) {
    const named = { lt: "<", gt: ">", amp: "&", quot: '"', apos: "'" };
    return s.replace(/&(lt|gt|amp|quot|apos|#\d+|#x[0-9a-fA-F]+);/g, (m, e) => {
      if (e.charAt(0) !== "#") return named[e];
      const cp = e.charAt(1) === "x" ? parseInt(e.slice(2), 16) : parseInt(e.slice(1), 10);
      return isFinite(cp) && cp >= 0 && cp <= 0x10ffff ? String.fromCodePoint(cp) : m;
    });
  }

  // --- 辅助 ---
  function esc(s) {
    if (s == null) return "";
    return String(s).replace(/[&<>"']/g, (c) => ({
      "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;",
    })[c]);
  }
  function safeParse(s) {
    try { return JSON.parse(s); } catch { return null; }
  }
  // num 任意值格式化成有限数字的文本(非数字回落 fallback,默认 0)——凡是进 HTML 的数值字段都过它
  function num(v, fallback) {
    const n = Number(v);
    if (isFinite(n)) return String(n);
    return String(fallback === undefined ? 0 : fallback);
  }
  // pct 进度百分比:收敛到 0~100 的整数(同时进文本与 style width)
  function pct(v) {
    const n = Number(v);
    return isFinite(n) ? Math.max(0, Math.min(100, Math.round(n))) : 0;
  }
  function stepsOf(v) { return Array.isArray(v) ? v : []; }
  // base64 → 文本(file(读)任务的文件内容)。atob 给的是「二进制串」(一个字符一个字节),直接当文本显示,
  // 中文这类多字节的 UTF-8 就是 ç¬¬äº 这样的乱码(第五轮第三十九批,真机:读一个含「第二行」的文件,卡片与历史详情里
  // 都是乱码)。按字节解:带 BOM 的按 BOM(PowerShell 5.1 的 > / Out-File 默认写 UTF-16LE),其余按 UTF-8,
  // 解不了的字节给替换符;纯 ASCII 原样。没有 BOM、又不是合法 UTF-8 的,按 GBK 再解一次——中文 Windows 上
  // Set-Content / Out-File -Encoding Default / cmd 的重定向写出来的就是这种(不带 BOM),按 UTF-8 解是一串替换符。
  function decodeB64Text(v) {
    var bin = atob(String(v));
    if (/^[\x00-\x7F]*$/.test(bin)) return bin;
    var bytes = new Uint8Array(bin.length);
    for (var i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    if (typeof TextDecoder !== "function") return bin; // 老浏览器:维持原样
    var b0 = bytes[0], b1 = bytes[1], b2 = bytes[2];
    if (b0 === 0xff && b1 === 0xfe) return new TextDecoder("utf-16le").decode(bytes.subarray(2));
    if (b0 === 0xfe && b1 === 0xff) return new TextDecoder("utf-16be").decode(bytes.subarray(2));
    if (b0 === 0xef && b1 === 0xbb && b2 === 0xbf) return new TextDecoder("utf-8").decode(bytes.subarray(3));
    var text = new TextDecoder("utf-8").decode(bytes);
    if (/\uFFFD/.test(text)) {
      try {
        var gbk = new TextDecoder("gbk").decode(bytes);
        if (!/\uFFFD/.test(gbk)) text = gbk; // GBK 也解不出替换符才采用
      } catch (e) { /* 这个浏览器不认 gbk 标签:维持 UTF-8 的结果 */ }
    }
    return text;
  }
  // imageSrc 只放行内嵌位图 data URL(截图执行器的输出形态);其余 scheme 一律不渲染
  function imageSrc(v) {
    return typeof v === "string" && /^data:image\/(?:png|jpe?g|gif|webp|bmp);base64,[A-Za-z0-9+/=]+$/.test(v) ? v : "";
  }
  // eventData 取 SSE 事件的 data 载荷({data: {...}})。坏帧 / 形状不对返回 null,监听器不抛。
  function eventData(e) {
    const o = safeParse(e.data);
    const d = o && typeof o === "object" ? o.data : null;
    return d && typeof d === "object" && !Array.isArray(d) ? d : null;
  }
  // eventAgentID 取事件帧里 Agent 的 ID。Relay 的 agent_offline 没有 data,agent_id 在帧的顶层;带 data 的帧
  //(agent_online)从 data 里取。只认 data.agent_id 时 agent_offline 整帧被丢掉(第五轮第三十九批)。
  function eventAgentID(e) {
    const o = safeParse(e.data);
    if (!o || typeof o !== "object") return "";
    const d = o.data;
    if (d && typeof d === "object" && typeof d.agent_id === "string") return d.agent_id;
    return typeof o.agent_id === "string" ? o.agent_id : "";
  }
  // own 表查找(不命中原型链上的 constructor 之类的键)
  function own(map, key) {
    return Object.prototype.hasOwnProperty.call(map, key) ? map[key] : undefined;
  }

  // 结果流里的取消按钮(委托:结果卡片是整块重画的,按钮每次都是新元素)
  const resultStream = document.getElementById("result-stream");
  if (resultStream) {
    resultStream.addEventListener("click", function (ev) {
      const btn = ev.target && ev.target.closest ? ev.target.closest("button[data-cancel]") : null;
      if (btn) window.__cancelTask(btn.getAttribute("data-cancel"));
    });
  }

  // --- 启动 ---
  refreshAgents();
  subscribeSSE();
  refreshMetrics();
  setInterval(refreshAgents, 10000); // 兜底轮询
  setInterval(refreshMetrics, 5000); // metrics 轮询

  // H5：交互式终端（零依赖原生实现，不用 xterm.js 保持单文件部署）
  state.shellSession = null;
  state.shellOutput = "";

  window.__openShell = async function () {
    if (!state.selected) { alert("请先选择一个 Agent"); return; }
    const panel = document.getElementById("shell-panel");
    const term = document.getElementById("terminal");
    panel.style.display = "block";
    term.innerHTML = '<span style="color:#8b949e">正在开启终端...</span>';

    try {
      const r = await apiFetch("/api/shell/open", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ agent_id: state.selected, cols: 80, rows: 24 }),
      });
      const data = await r.json();
      if (!r.ok) { term.innerHTML = '<span style="color:#f85149">开启失败: ' + esc(data.error || "") + "</span>"; return; }
      state.shellSession = data.session_id;
      state.shellOutput = "";
      // I1：内联终端 UI（输出区 + 输入框 + 发送 / 关闭按钮）。事件在 attachShellControls 里挂,这里不再写内联事件属性
      term.innerHTML =
        '<div style="margin-bottom:8px"><span style="color:#3fb950">● 终端已连接</span> ' +
        '<span style="color:#8b949e;font-size:12px">session=' + esc(data.session_id) + '</span>' +
        ' <button class="cancel-btn" id="shell-close">关闭</button></div>' +
        '<pre id="shell-content" style="white-space:pre-wrap;word-break:break-all;max-height:400px;overflow-y:auto;margin:0"></pre>' +
        '<div style="margin-top:8px;display:flex;gap:8px">' +
        '<input id="shell-input" placeholder="输入命令，Enter 发送..." ' +
        'style="flex:1;background:#0d1117;border:1px solid #30363d;color:#c9d1d9;padding:6px;border-radius:4px;font-family:monospace">' +
        '<button id="shell-send">发送</button>' +
        '</div>';
      attachShellControls();
      setTimeout(function() { var i = document.getElementById("shell-input"); if (i) i.focus(); }, 100);
    } catch (e) {
      term.innerHTML = '<span style="color:#f85149">错误: ' + esc(e.message) + "</span>";
    }
  };

  // 终端的输入框与两个按钮。Enter 与「发送」走同一个函数:发「输入框里的内容 + 换行」。
  // 此前 Enter 是输入框上的内联 onkeydown,只发文本不带换行——按了 Enter 命令不执行,下一条命令粘在同一行上才被执行
  //(第五轮第三十九批,真机:Write-Output a [Enter] Write-Output b [发送] → 执行的是「Write-Output aWrite-Output b」)。
  // 空输入按 Enter / 点「发送」发一个换行,和真终端一样只是多出一个提示符。
  function attachShellControls() {
    var input = document.getElementById("shell-input");
    var send = document.getElementById("shell-send");
    var closeBtn = document.getElementById("shell-close");
    if (!input) return;
    var sendLine = function () {
      var text = input.value;
      input.value = "";
      window.__sendInput(text + "\n");
    };
    input.addEventListener("keydown", function (ev) {
      if (ev.key !== "Enter") return;
      if (ev.preventDefault) ev.preventDefault();
      sendLine();
    });
    if (send) send.addEventListener("click", sendLine);
    if (closeBtn) closeBtn.addEventListener("click", window.__closeShell);
  }

  window.__shellSend = async function (text) {
    if (!state.shellSession) return;
    await window.__sendInput(text);
  };

  window.__sendInput = async function (text) {
    if (!state.shellSession) return;
    var why = "";
    try {
      var r = await apiFetch("/api/shell/input", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          session_id: state.shellSession,
          agent_id: state.selected,
          data_b64: btoa(unescape(encodeURIComponent(text))),
        }),
      });
      if (r.ok) return;
      var j = await r.json().catch(function () { return null; });
      why = j && j.error ? String(j.error) : "HTTP " + r.status;
    } catch (e) {
      why = e.message;
    }
    // 这条输入没有送到 Agent(命令策略拦截 403 / Agent 不在线 404 / 转发失败 502,或网络错误):写进终端。
    // 此前应答和异常都不看——输入就这么没了,终端里什么也不出现(第五轮第三十九批,真机:输入 Format-Volume
    // 被 Relay 的策略拦下,页面上没有一句话)。
    var content = document.getElementById("shell-content");
    if (!content) return;
    var line = document.createElement("span");
    line.style.color = "#f85149";
    line.textContent = "[发送失败: " + why + "]"; // 文本节点:原因里带 < > 也不进 HTML
    content.appendChild(document.createTextNode("\n"));
    content.appendChild(line);
    content.appendChild(document.createTextNode("\n"));
    var term = document.getElementById("terminal");
    if (term) term.scrollTop = term.scrollHeight;
  };

  window.__closeShell = async function () {
    if (!state.shellSession) return;
    var sid = state.shellSession;
    state.shellSession = null;
    try {
      await apiFetch("/api/shell/close", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ session_id: sid, agent_id: state.selected }),
      });
    } catch (e) {}
    var content = document.getElementById("shell-content");
    if (content) { content.innerHTML += '\n<span style="color:#8b949e">[会话已关闭]</span>'; }
  };

  // SSE 已订阅 shell_output 事件（在 subscribeSSE 里加监听）

  // J3：大文件传输进度（SSE,由 subscribeSSE 挂到每个连接上）。数值字段是 Agent 上报的,
  // 进度条宽度同时进文本与 style,统一过 pct / num。
  function onXferProgress(e) {
    const data = eventData(e);
    const el = document.getElementById("xfer-progress");
    if (!data || !el) return;
    const p = pct(data.percent);
    const mb = ((Number(data.bytes_done) || 0) / 1048576).toFixed(1);
    const totalMB = Number(data.total) > 0 ? (Number(data.total) / 1048576).toFixed(1) : "?";
    const speedMB = Number(data.speed_bps) > 0 ? (Number(data.speed_bps) / 1048576).toFixed(1) : "0";
    el.innerHTML = '<div style="background:#21262d;border-radius:4px;padding:8px">' +
      '<div style="display:flex;justify-content:between">' +
      '<span>' + p + '% (' + mb + '/' + totalMB + ' MB)</span>' +
      '<span style="color:#8b949e">' + speedMB + ' MB/s</span></div>' +
      '<div style="background:#0d1117;border-radius:2px;height:20px;margin-top:4px">' +
      '<div style="background:#238636;height:100%;width:' + p + '%;border-radius:2px"></div>' +
      '</div></div>';
  }

  function onXferComplete(e) {
    const data = eventData(e);
    const el = document.getElementById("xfer-progress");
    if (!data || !el) return;
    if (data.success) {
      el.innerHTML += '<div style="color:#3fb950;margin-top:4px">✓ 传输完成 sha256=' + esc(String(data.sha256_actual || "").substring(0, 16)) + '...</div>';
    } else {
      el.innerHTML += '<div style="color:#f85149;margin-top:4px">✗ 传输失败: ' + esc(data.error || "") + '</div>';
    }
  }

  // J3：上传文件（B2：用 XMLHttpRequest 显示上传进度）
  window.__uploadFile = function () {
    if (!state.selected) { alert("请先选择 Agent"); return; }
    var path = document.getElementById("xfer-upload-path").value;
    var fileInput = document.getElementById("xfer-file-input");
    if (!path || !fileInput.files[0]) { alert("请填写路径并选择文件"); return; }
    var file = fileInput.files[0];
    var transferID = "xfer-" + Date.now();
    var el = document.getElementById("xfer-progress");
    el.innerHTML = '<span style="color:#d29922">⏳ 上传中... 0%</span>';

    var xhr = new XMLHttpRequest();
    xhr.open("POST", api("/api/transfer/upload?agent_id=" + encodeURIComponent(state.selected) +
      "&path=" + encodeURIComponent(path) + "&transfer_id=" + transferID));
    if (getToken()) xhr.setRequestHeader("Authorization", "Bearer " + getToken());
    xhr.upload.onprogress = function (ev) {
      if (ev.lengthComputable) {
        var pct = Math.round(ev.loaded * 100 / ev.total);
        var mb = (ev.loaded / 1048576).toFixed(1);
        var totalMB = (ev.total / 1048576).toFixed(1);
        el.innerHTML = '<div style="background:#21262d;border-radius:4px;padding:8px">' +
          '<div>上传: ' + pct + '% (' + mb + '/' + totalMB + ' MB)</div>' +
          '<div style="background:#0d1117;border-radius:2px;height:16px;margin-top:4px">' +
          '<div style="background:#58a6ff;height:100%;width:' + pct + '%;border-radius:2px"></div></div></div>';
      }
    };
    xhr.onload = function () {
      if (xhr.status === 200) {
        var result = safeParse(xhr.responseText) || {};
        el.innerHTML = '<div style="color:#3fb950">✓ 上传成功 ' + esc(num(result.bytes, "?")) + ' bytes</div>' +
          '<div style="color:#8b949e;font-size:12px">SHA256: ' + esc(String(result.sha256 || "").substring(0, 32)) + '...</div>';
      } else {
        var e = safeParse(xhr.responseText);
        el.innerHTML = e && e.error
          ? '<span style="color:#f85149">上传失败: ' + esc(e.error) + '</span>'
          : '<span style="color:#f85149">上传失败: HTTP ' + esc(xhr.status) + '</span>';
      }
    };
    xhr.onerror = function () { el.innerHTML = '<span style="color:#f85149">网络错误</span>'; };
    xhr.send(file);
  };

  // 下载文件。/api/transfer/download 只认 POST(路由从 J2 起就是这样;凭证走同源 cookie——表单设不了 Authorization 头),
  // 所以用隐藏表单 POST 到隐藏 iframe:浏览器原生流式落盘(不走 blob,大文件不占内存),文件名取 Relay 的 Content-Disposition。
  // 第五轮第三十七批——此前用 <a href>,发的是 GET:Relay 一律回 405,Chromium 把这个下载取消掉(下载栏里一条 canceled),
  // 这里 2 秒后还写「下载已启动」;更早的 fetch() 没写 method,同样是 GET。控制台的下载从上线起就没成功过。
  // Relay 拒绝时回的是 JSON:能在 iframe 里显示的应答才会触发 load → 把原因写在这里;真正的附件下载不会让 iframe 导航。
  var xferDl = null; // 当前这一次下载的状态(被拒之后,定时器不再把提示翻成「已交给浏览器」)
  window.__downloadFile = function () {
    if (!state.selected) { alert("请先选择 Agent"); return; }
    var path = document.getElementById("xfer-download-path").value;
    if (!path) { alert("请填写路径"); return; }
    var transferID = "xfer-" + Date.now();
    var url = api("/api/transfer/download?agent_id=" + encodeURIComponent(state.selected) +
      "&path=" + encodeURIComponent(path) + "&transfer_id=" + transferID);
    var el = document.getElementById("xfer-progress");
    el.innerHTML = '<span style="color:#d29922">⏳ 下载中(已向 Relay 发出请求)...</span>';
    var frame = document.getElementById("xfer-dl-frame");
    if (!frame) {
      frame = document.createElement("iframe");
      frame.id = "xfer-dl-frame";
      frame.name = "xfer-dl-frame";
      frame.style.display = "none";
      frame.addEventListener("load", function () {
        var text = "";
        try {
          text = frame.contentDocument && frame.contentDocument.body ? String(frame.contentDocument.body.innerText || "") : "";
        } catch (e) { text = ""; }
        text = text.trim();
        if (!text || !xferDl) return; // 刚插进页面时的 about:blank
        xferDl.refused = true;
        var j = safeParse(text);
        var why = j && j.error ? String(j.error) : text.slice(0, 200); // 不是 JSON(网关的错误页):给前 200 字
        el.innerHTML = '<span style="color:#f85149">下载失败: ' + esc(why) + "</span>";
      });
      document.body.appendChild(frame);
    }
    xferDl = { refused: false };
    // 凭证由同源 cookie(reins_token)自动携带——表单 POST 设不了 Authorization 头
    var form = document.createElement("form");
    form.method = "post";
    form.action = url;
    form.target = frame.name;
    document.body.appendChild(form);
    form.submit();
    form.remove();
    var cur = xferDl;
    setTimeout(function () {
      // iframe 没载入任何应答 = 浏览器在收文件。只能说「交给浏览器了」:进度、存到哪、成没成,这里都看不到。
      if (!cur.refused) {
        el.innerHTML = '<span style="color:#3fb950">✓ 下载已交给浏览器(进度与保存位置看浏览器的下载管理器)</span>';
      }
    }, 2000);
  };

  // shell_output / shell_close 事件处理(由 subscribeSSE 挂到每个连接上)
  function onShellOutput(e) {
    const data = eventData(e);
    if (!data) return;
    const content = document.getElementById("shell-content");
    if (data.exit) {
      if (content) { content.innerHTML += '<span style="color:#8b949e">\n[进程退出 code=' + esc(data.exit_code !== undefined ? data.exit_code : "?") + "]</span>\n"; }
      state.shellSession = null;
      return;
    }
    if (data.data_b64) {
      let decoded = "";
      try { decoded = decodeURIComponent(escape(atob(String(data.data_b64)))); } catch (err) { decoded = ""; }
      state.shellOutput += decoded;
      if (content) {
        content.textContent += decoded;
        // 自动滚动到底
        const term = document.getElementById("terminal");
        if (term) { term.scrollTop = term.scrollHeight; }
      }
    }
  }

  function onShellClose() {
    const content = document.getElementById("shell-content");
    if (content) { content.innerHTML += '<span style="color:#8b949e">\n[会话已关闭]</span>\n'; }
    state.shellSession = null;
  }

  // === P2-8 批量分发(POST /api/batch 异步批次 + 轮询进度可视化) ===
  let batchTimer = null;

  window.__submitBatch = async function () {
    const tag = (document.getElementById("batch-tag") || {}).value || "";
    const cmd = (document.getElementById("batch-cmd") || {}).value || "";
    const timeout = parseInt((document.getElementById("batch-timeout") || {}).value, 10) || 60;
    const retries = parseInt((document.getElementById("batch-retries") || {}).value, 10) || 0;
    if (!tag || !cmd) { alert("目标标签与命令必填"); return; }
    try {
      const r = await apiFetch("/api/batch", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ tag, type: "powershell", payload: { command: cmd }, timeout, max_retries: retries }),
      });
      const data = await r.json();
      if (!r.ok) { alert("批量下发失败: " + (data.error || r.status)); return; }
      document.getElementById("batch-progress").style.display = "block";
      document.getElementById("batch-summary").textContent = "批次 " + String(data.batch_id || "").slice(0, 16) + "… 已提交,目标 " + data.total + " 个";
      document.getElementById("batch-bar").style.width = "0%";
      document.getElementById("batch-targets").innerHTML = "";
      if (batchTimer) clearInterval(batchTimer);
      const poll = async function () {
        try {
          const pr = await apiFetch("/api/batch/" + encodeURIComponent(data.batch_id));
          if (!pr.ok) { clearInterval(batchTimer); return; }
          const snap = await pr.json();
          renderBatchProgress(snap);
          if (snap.status === "finished") clearInterval(batchTimer);
        } catch (e) { /* 网络抖动,下轮重试 */ }
      };
      poll();
      batchTimer = setInterval(poll, 1000);
    } catch (e) { alert("批量下发异常: " + e.message); }
  };

  function renderBatchProgress(snap) {
    const summary = document.getElementById("batch-summary");
    const bar = document.getElementById("batch-bar");
    const eta = document.getElementById("batch-eta");
    if (!summary || !bar) return;
    const done = (snap.done || 0), total = (snap.total || 0);
    // 成功 / 失败数的是任务的执行结果;「在跑」是已投递、还没出结果的目标(归零之前批次不会 finished)
    summary.textContent = "✓ " + snap.succeeded + " 成功 · ✗ " + snap.failed + " 失败 · ↻ " + (snap.executing || 0) + " 在跑 · ⋯ " + snap.pending + " 待投 · " + done + "/" + total;
    bar.style.width = Number(snap.percent || 0).toFixed(1) + "%";
    bar.style.background = snap.status === "finished"
      ? ((snap.failed || 0) > 0 ? "#d29922" : "#3fb950")
      : "#2f81f7";
    eta.textContent = snap.status === "finished"
      ? ("完成 · 成功率 " + Math.round((snap.success_rate || 0) * 100) + "% · 耗时 " + ((snap.elapsed_ms || 0) / 1000).toFixed(1) + "s")
      : (snap.eta_ms ? "ETA " + (snap.eta_ms / 1000).toFixed(0) + "s" : "");
    const box = document.getElementById("batch-targets");
    if (box && Array.isArray(snap.states)) {
      const color = { succeeded: "#3fb950", failed: "#f85149", running: "#2f81f7", executing: "#2f81f7", pending: "#8b949e" };
      // 每个状态项单独兜底:一个畸形项不能让整张列表渲染不出来(此前的 map 会整段抛掉,
      // 异常被轮询的 catch 吞掉,界面上一片空白也不报错)
      box.innerHTML = snap.states.map(function (st) {
        if (!st || typeof st !== "object") return "";
        const id = String(st.AgentID === undefined || st.AgentID === null ? "" : st.AgentID).slice(0, 28);
        const status = String(st.Status === undefined || st.Status === null ? "" : st.Status);
        const err = String(st.Error === undefined || st.Error === null ? "" : st.Error);
        const attempt = Number(st.Attempt) > 1 ? " (第" + Math.floor(Number(st.Attempt)) + "次)" : "";
        return '<div style="border:1px solid #30363d;border-radius:6px;padding:6px 8px;overflow:hidden">' +
          '<span style="color:' + (own(color, status) || "#8b949e") + '">●</span> <b>' + esc(id) + "</b>" +
          '<span style="float:right;opacity:.75">' + esc(status + attempt) + "</span>" +
          (err ? '<div style="opacity:.7;white-space:nowrap;text-overflow:ellipsis;overflow:hidden" title="' + esc(err) + '">' + esc(err) + "</div>" : "") +
          "</div>";
      }).join("");
    }
  }

  // ===================================================================
  // Tab 导航 + 任务历史 + 审计日志(UI 打磨:任务/审计可视化)
  // ===================================================================

  const PAGE_SIZE = 20;

  // --- Tab 切换 ---
  window.__switchTab = function (pageId, btn) {
    document.querySelectorAll(".tab-page").forEach(function (p) { p.classList.remove("active"); });
    document.querySelectorAll(".tab").forEach(function (t) { t.classList.remove("active"); });
    var page = document.getElementById(pageId);
    if (page) page.classList.add("active");
    if (btn) btn.classList.add("active");
    // 惰性加载:首次切到历史/审计页时拉数据
    if (pageId === "page-history" && !state.histLoaded) window.__loadTasks(0);
    if (pageId === "page-audit" && !state.auditLoaded) window.__loadAudit(0);
  };

  // SSE task_result 到达时,若对应页可见则刷新(30s 节流防批量任务刷屏)
  var lastTableRefresh = 0;
  function maybeRefreshTables() {
    var now = Date.now();
    if (now - lastTableRefresh < 30000) return;
    var histActive = document.getElementById("page-history") && document.getElementById("page-history").classList.contains("active");
    var auditActive = document.getElementById("page-audit") && document.getElementById("page-audit").classList.contains("active");
    if (histActive) { lastTableRefresh = now; window.__loadTasks(state.histOffset || 0, true); }
    if (auditActive) { lastTableRefresh = now; window.__loadAudit(state.auditOffset || 0, true); }
  }

  // --- 状态徽章 ---
  var BADGE_CLS = { completed: "completed", failed: "failed", cancelled: "cancelled" };
  var BADGE_LABEL = { pending: "待投递", dispatched: "已投递", acknowledged: "执行中", completed: "已完成", failed: "失败", cancelled: "已取消" };
  function statusBadge(status) {
    var s = status === undefined || status === null ? "" : String(status);
    var cls = own(BADGE_CLS, s) || "running";
    var label = own(BADGE_LABEL, s) || s;
    return '<span class="badge ' + cls + '">' + esc(label) + "</span>";
  }

  function fmtTime(ms) {
    if (!ms) return "—";
    return new Date(ms).toLocaleString();
  }

  // --- 任务历史 ---
  window.__loadTasks = async function (offset, silent) {
    try {
      var status = (document.getElementById("hist-status") || {}).value || "";
      var type = (document.getElementById("hist-type") || {}).value || "";
      var agent = (document.getElementById("hist-agent") || {}).value || "";
      var q = "/api/tasks?limit=" + PAGE_SIZE + "&offset=" + (offset || 0);
      if (status) q += "&status=" + encodeURIComponent(status);
      if (type) q += "&type=" + encodeURIComponent(type);
      if (agent) q += "&agent_id=" + encodeURIComponent(agent);
      var r = await apiFetch(q);
      if (!r.ok) {
        document.getElementById("hist-tbody").innerHTML =
          '<tr><td colspan="6" class="empty small">' + (r.status === 503 ? "持久化未启用" : "加载失败 HTTP " + r.status) + "</td></tr>";
        return;
      }
      var data = await r.json();
      state.histLoaded = true;
      state.histOffset = offset || 0;
      state.histTotal = data.total || 0;
      var seen = state.seenAgentIds;
      (data.tasks || []).forEach(function (t) {
        var id = t.request && t.request.agent_id;
        if (id && seen.indexOf(id) < 0) { seen.push(id); if (seen.length > 200) seen.shift(); }
      });
      renderTaskRows(data.tasks || []);
      renderPager("hist", state.histOffset, data.count || 0, data.total || 0);
    } catch (e) {
      if (!silent) alert("任务历史加载失败: " + e.message);
    }
  };

  function renderTaskRows(tasks) {
    var tbody = document.getElementById("hist-tbody");
    if (!tasks.length) {
      tbody.innerHTML = '<tr><td colspan="6" class="empty small">当前筛选条件下没有任务记录</td></tr>';
      return;
    }
    tbody.innerHTML = "";
    tasks.forEach(function (t) {
      if (!t || typeof t !== "object") return; // 一条坏记录不能让整张表渲染不出来
      var tr = document.createElement("tr");
      tr.className = "rowclick";
      tr.onclick = function () { toggleTaskDetail(tr, t); };
      var req = t.request && typeof t.request === "object" ? t.request : {};
      var payloadDesc = "";
      try {
        var p = typeof req.payload === "string" ? JSON.parse(req.payload || "{}") : (req.payload || {});
        payloadDesc = p && typeof p === "object"
          ? String(p.command || p.path || p.url || p.intent || (p.content ? "脚本 " + String(p.content).length + " 字符" : "") || "")
          : "";
      } catch (e) { payloadDesc = ""; }
      tr.innerHTML =
        "<td>" + esc(fmtTime(t.created_at)) + "</td>" +
        '<td class="cell-id">' + esc(req.task_id) + "</td>" +
        "<td>" + esc(req.type) + "</td>" +
        '<td class="cell-id">' + esc(req.agent_id || "") + "</td>" +
        "<td>" + statusBadge(t.status) + "</td>" +
        '<td class="cell-detail" title="' + esc(payloadDesc) + '">' + esc(payloadDesc) + "</td>";
      tbody.appendChild(tr);
    });
  }

  // 行详情:拉 /api/tasks/{id} 取结果,按类型渲染
  var openDetailTaskId = null;
  function toggleTaskDetail(tr, t) {
    var taskId = String((t && t.request && t.request.task_id) || "");
    var existing = document.getElementById("hist-detail-row");
    if (existing) existing.remove();
    if (openDetailTaskId === taskId) { openDetailTaskId = null; return; }
    openDetailTaskId = taskId;
    var row = document.createElement("tr");
    row.className = "detail-row";
    row.id = "hist-detail-row";
    var cell = document.createElement("td");
    cell.colSpan = 6;
    cell.innerHTML = '<div class="kv">加载结果中…</div>';
    row.appendChild(cell);
    tr.after(row);
    apiFetch("/api/tasks/" + encodeURIComponent(taskId))
      .then(function (r) { return r.ok ? r.json() : { task: t, result: null, error: "HTTP " + r.status }; })
      .then(function (d) {
        if (openDetailTaskId !== taskId) return; // 已切到别的行
        cell.innerHTML = renderTaskDetail(t, d.result);
      })
      .catch(function (e) {
        cell.innerHTML = '<div class="kv">结果加载失败: ' + esc(e.message) + "</div>";
      });
  }

  // 按任务类型渲染结果详情(截图/文件内容/命令输出)
  function renderTaskDetail(t, result) {
    var req = t && t.request && typeof t.request === "object" ? t.request : {};
    var head = '<div class="kv">任务 <b>' + esc(req.task_id) + "</b> · 类型 <b>" + esc(req.type) +
      "</b> · Agent <b>" + esc(req.agent_id || "") + "</b> · 状态 <b>" + esc(t.status) + "</b> · 创建 " + esc(fmtTime(t.created_at)) + "</div>";
    // 请求 payload 摘要
    var payloadPre = "";
    try {
      var p = typeof req.payload === "string" ? JSON.parse(req.payload || "{}") : (req.payload || {});
      var shown = p && typeof p === "object" ? Object.assign({}, p) : {};
      // 长内容截断展示(完整内容在审计/结果里)
      ["command", "content", "content_b64", "intent"].forEach(function (k) {
        if (shown[k] && String(shown[k]).length > 400) shown[k] = String(shown[k]).slice(0, 400) + "…(" + String(shown[k]).length + " 字符)";
      });
      payloadPre = '<div class="kv">请求参数</div><div class="detail-pre">' + esc(JSON.stringify(shown, null, 2)) + "</div>";
    } catch (e) { /* payload 展示失败不致命 */ }
    if (!result) return head + payloadPre + '<div class="kv">暂无结果(任务未到终态或结果已被清理)</div>';
    var body = "";
    if (result.error) body += '<div class="kv" style="color:#f85149">错误: ' + esc(result.error) + "</div>";
    if (result.stdout) body += '<div class="kv">stdout</div><div class="detail-pre">' + esc(result.stdout) + "</div>";
    if (result.stderr) body += '<div class="kv" style="color:#f85149">stderr</div><div class="detail-pre">' + esc(result.stderr) + "</div>";
    if (result.data) {
      var dataObj = typeof result.data === "string" ? safeParse(result.data) : result.data;
      if (dataObj && typeof dataObj === "object") {
        // 截图只放行内嵌位图 data URL(与结果流同一条规则)
        var shot = imageSrc(dataObj.image || dataObj.screenshot);
        if (shot) {
          body += '<div class="kv">截图</div><img class="detail-img" src="' + shot + '">';
        }
        if (dataObj.content_b64) {
          var decoded;
          try { decoded = decodeB64Text(dataObj.content_b64); } catch (e) { decoded = "(base64 解码失败)"; }
          body += '<div class="kv">文件内容 (' + num(dataObj.bytes || decoded.length) + " bytes)</div><div class=\"detail-pre\">" + esc(decoded) + "</div>";
        }
        if (dataObj.steps) {
          body += '<div class="kv">交互步骤 (' + num(stepsOf(dataObj.steps).length) + ")</div><div class=\"detail-pre\">" + esc(JSON.stringify(dataObj.steps, null, 2)) + "</div>";
        }
        // 其余结构化数据兜底展示(坐标/URL/版本号等)
        var rest = Object.assign({}, dataObj);
        delete rest.image; delete rest.screenshot; delete rest.content_b64; delete rest.steps;
        if (Object.keys(rest).length) {
          body += '<div class="kv">结构化数据</div><div class="detail-pre">' + esc(JSON.stringify(rest, null, 2)) + "</div>";
        }
      }
    }
    var dur = result.duration_ms ? " · 耗时 " + num(result.duration_ms) + "ms" : "";
    var outcome = result.success
      ? '<span class="badge completed">✓ 成功' + dur + "</span>"
      : '<span class="badge failed">✗ 失败' + dur + "</span>";
    return head + '<div class="kv">结果 ' + outcome + " · 退出码 " + esc(result.exit_code !== undefined ? result.exit_code : "?") + "</div>" + body + payloadPre;
  }

  window.__histPrev = function () { if ((state.histOffset || 0) > 0) window.__loadTasks(Math.max(0, (state.histOffset || 0) - PAGE_SIZE)); };
  window.__histNext = function () {
    var off = (state.histOffset || 0) + PAGE_SIZE;
    if (off < (state.histTotal || 0)) window.__loadTasks(off);
  };

  // --- 审计日志 ---
  var AUDIT_EVENT_CLASS = {
    task_blocked: "crit", agent_revoked: "crit", task_max_attempts: "crit",
    task_failed: "warn", power_executed: "warn", shell_blocked: "warn", cron_blocked: "warn", dag_rejected: "warn",
    agent_online: "info",
  };

  window.__loadAudit = async function (offset, silent) {
    try {
      var ev = (document.getElementById("audit-event") || {}).value || "";
      var agent = (document.getElementById("audit-agent") || {}).value || "";
      var since = (document.getElementById("audit-since") || {}).value || "24h";
      var q = "/api/audit/query?limit=" + PAGE_SIZE + "&offset=" + (offset || 0) + "&since=" + encodeURIComponent(since);
      if (ev) q += "&event=" + encodeURIComponent(ev);
      if (agent) q += "&agent_id=" + encodeURIComponent(agent);
      var r = await apiFetch(q);
      if (!r.ok) {
        document.getElementById("audit-tbody").innerHTML =
          '<tr><td colspan="6" class="empty small">' + (r.status === 503 ? "审计未启用(Relay 需开启审计)" : "加载失败 HTTP " + r.status) + "</td></tr>";
        state.auditLoaded = true;
        renderPager("audit", offset || 0, 0, 0);
        return;
      }
      var data = await r.json();
      state.auditLoaded = true;
      state.auditOffset = offset || 0;
      state.auditTotal = data.total || 0;
      // 匹配的记录超过单次可翻页的上限(第五轮第三十五批起 Relay 用 truncated 说明):给出提示,分页条的总数带「+」
      var note = document.getElementById("audit-note");
      if (note) {
        note.innerHTML = data.truncated
          ? '<span style="color:#d29922">⚠ 匹配的记录超过 ' + esc(String(data.total)) + " 条,只能翻看最新的 " + esc(String(data.total)) + " 条;更早的请缩小时间范围,或按事件 / Agent 筛选</span>"
          : "";
      }
      renderAuditRows(data.entries || []);
      renderPager("audit", state.auditOffset, data.count || 0, data.total || 0, !!data.truncated);
    } catch (e) {
      if (!silent) alert("审计加载失败: " + e.message);
    }
  };

  function renderAuditRows(entries) {
    var tbody = document.getElementById("audit-tbody");
    if (!entries.length) {
      tbody.innerHTML = '<tr><td colspan="6" class="empty small">当前筛选条件下没有审计记录</td></tr>';
      return;
    }
    tbody.innerHTML = "";
    entries.forEach(function (e) {
      var tr = document.createElement("tr");
      tr.className = "rowclick";
      tr.onclick = function () { toggleAuditDetail(tr, e); };
      var cls = own(AUDIT_EVENT_CLASS, e.event) || "running";
      tr.innerHTML =
        "<td>" + esc(fmtTime(e.ts)) + "</td>" +
        '<td><span class="badge ' + cls + '">' + esc(e.event) + "</span></td>" +
        '<td class="cell-id">' + esc(e.agent_id || "—") + "</td>" +
        '<td class="cell-id">' + esc(e.task_id || "—") + "</td>" +
        "<td>" + esc(e.operator || "—") + "</td>" +
        '<td class="cell-detail" title="' + esc(e.detail || "") + '">' + esc(e.detail || "") + "</td>";
      tbody.appendChild(tr);
    });
  }

  var openAuditDetailTS = null;
  function toggleAuditDetail(tr, e) {
    var existing = document.getElementById("audit-detail-row");
    if (existing) existing.remove();
    if (openAuditDetailTS === e.ts + e.event) { openAuditDetailTS = null; return; }
    openAuditDetailTS = e.ts + e.event;
    var row = document.createElement("tr");
    row.className = "detail-row";
    row.id = "audit-detail-row";
    var cell = document.createElement("td");
    cell.colSpan = 6;
    cell.innerHTML =
      '<div class="kv">完整记录(hash chain 防篡改——prev_hash 应与上一条 this_hash 衔接)</div>' +
      '<div class="detail-pre">' + esc(JSON.stringify(e, null, 2)) + "</div>";
    row.appendChild(cell);
    tr.after(row);
  }

  window.__auditPrev = function () { if ((state.auditOffset || 0) > 0) window.__loadAudit(Math.max(0, (state.auditOffset || 0) - PAGE_SIZE)); };
  window.__auditNext = function () {
    var off = (state.auditOffset || 0) + PAGE_SIZE;
    if (off < (state.auditTotal || 0)) window.__loadAudit(off);
  };

  // SIEM 导出:走 fetch 再落盘(第五轮第三十六批——此前走 window.open:看不到 X-Audit-Truncated、被截断了没人知道,
  // Relay 回 400 / 503 时新标签页里只有一串 JSON,一次只给默认的 1000 条,文件名取自地址、没有扩展名)。
  // export 认 event / agent_id 过滤(第三十四批起;此前被忽略)。审计文件是旧的在前,截断时留下的是最早的那些——提示里说清楚。
  var EXPORT_LIMIT = 20000; // 与 Relay 的导出上限(/api/audit/export 的 limit 上限)一致
  function setAuditNote(html) {
    var note = document.getElementById("audit-note");
    if (note) note.innerHTML = html;
  }
  // relayErrorText 取 Relay 用 errMap 给的原因(4xx / 5xx 的 JSON 应答);取不到给空串
  async function relayErrorText(r) {
    try {
      var j = await r.json();
      return j && j.error ? String(j.error) : "";
    } catch (e) {
      return "";
    }
  }
  // exportFileName 从 Content-Disposition 取文件名(只留安全字符);没有就用 fallback
  function exportFileName(disposition, fallback) {
    var m = /filename\*?=(?:UTF-8'')?"?([^";]+)"?/i.exec(disposition || "");
    return m ? m[1].trim().replace(/[^\w.\-]/g, "_") : fallback;
  }
  window.__exportAudit = async function () {
    var since = (document.getElementById("audit-since") || {}).value || "24h";
    var ev = (document.getElementById("audit-event") || {}).value || "";
    var agent = (document.getElementById("audit-agent") || {}).value || "";
    var q = "/api/audit/export?format=json&since=" + encodeURIComponent(since) + "&limit=" + EXPORT_LIMIT;
    if (ev) q += "&event=" + encodeURIComponent(ev);
    if (agent) q += "&agent_id=" + encodeURIComponent(agent);
    setAuditNote('<span style="color:#d29922">⏳ 导出中…</span>');
    try {
      // 凭证:apiFetch 自动带 Authorization / 同源 cookie
      var r = await apiFetch(q);
      if (!r.ok) {
        setAuditNote('<span style="color:#f85149">' + esc("导出失败 HTTP " + r.status + ": " + await relayErrorText(r)) + "</span>");
        return;
      }
      var truncated = r.headers.get("X-Audit-Truncated") === "1";
      var blob = await r.blob();
      var name = exportFileName(r.headers.get("Content-Disposition"), "audit-" + since + ".ndjson");
      var url = URL.createObjectURL(blob);
      var a = document.createElement("a");
      a.href = url;
      a.download = name;
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(function () { URL.revokeObjectURL(url); }, 60000); // 下载开始之前这个地址要活着
      setAuditNote(truncated
        ? '<span style="color:#d29922">⚠ 这个范围里的记录超过 ' + EXPORT_LIMIT + " 条,文件里是最早的 " + EXPORT_LIMIT + " 条;更新的记录请缩小时间范围,或按事件 / Agent 筛选后再导(" + esc(name) + ")</span>"
        : '<span style="color:#3fb950">✓ 已导出 ' + esc(name) + "</span>");
    } catch (e) {
      setAuditNote('<span style="color:#f85149">' + esc("导出失败: " + (e && e.message ? e.message : e)) + "</span>");
    }
  };

  // --- 分页条渲染(hist/audit 共用) ---
  // more = 总数只是下限(审计查询被截断):写成「共 20000+ 条」
  function renderPager(prefix, offset, count, total, more) {
    var info = document.getElementById(prefix + "-pageinfo");
    var prev = document.getElementById(prefix + "-prev");
    var next = document.getElementById(prefix + "-next");
    if (!info) return;
    if (total === 0) {
      info.textContent = "无记录";
    } else {
      var page = Math.floor(offset / PAGE_SIZE) + 1;
      var pages = Math.max(1, Math.ceil(total / PAGE_SIZE));
      info.textContent = "第 " + page + "/" + pages + " 页 · 共 " + total + (more ? "+" : "") + " 条";
    }
    if (prev) prev.disabled = offset <= 0;
    if (next) next.disabled = offset + count >= total;
  }
})();
