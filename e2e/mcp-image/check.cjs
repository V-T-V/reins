// MCP 镜像 introspection 检查:评估一次 stdio 会话的 stdout / stderr。
//
//   node e2e/mcp-image/check.cjs <stdout-file> <stderr-file>
//
// 输入是 e2e/mcp-image/introspect.jsonl(七行:initialize / initialized 通知 /
// tools/list / resources/list / prompts/list / resources/templates/list / 一次 tools/call)。
// CI 的 docker-mcp 任务对着真实构建出的镜像运行它;本地也可直接对二进制的会话输出运行,
// 两边是同一份逻辑。退出码 0 = 通过。
//
// 不依赖任何第三方包,也不依赖 package.json:写成 CommonJS 是因为仓库的
// .gitignore 忽略 *.mjs,而 .js 在没有 package.json 的目录里本就按 CommonJS 跑——
// 用 .cjs 是把这一点写明,免得日后有人加了 "type": "module" 就坏掉。
// 断言口径见同目录 README.md。
const { readFileSync } = require("node:fs");

const [outFile, errFile] = process.argv.slice(2);
if (!outFile || !errFile) {
  console.error("usage: node check.cjs <stdout-file> <stderr-file>");
  process.exit(2);
}
const fail = (msg) => {
  console.error("FAIL: " + msg);
  process.exit(1);
};

// ---- stdout:每一行都必须是带 id 的 JSON-RPC 响应 ----
const lines = readFileSync(outFile, "utf8").split(/\r?\n/).filter((l) => l.length > 0);
const byId = new Map();
for (const line of lines) {
  let msg;
  try {
    msg = JSON.parse(line);
  } catch {
    fail("stdout 有非 JSON 行(日志或调试输出混进了协议通道): " + line.slice(0, 160));
  }
  if (msg.jsonrpc !== "2.0" || msg.id === undefined || msg.id === null) {
    fail("stdout 有不带 id 的消息(通知不回包;stdout 只应有响应): " + line.slice(0, 160));
  }
  if (byId.has(msg.id)) fail("stdout 出现重复的 id: " + msg.id);
  byId.set(msg.id, msg);
}
// 七行输入里六条是请求,通知不回包——所以恰好六条响应
if (lines.length !== 6) {
  fail(`stdout 应恰好 6 条响应(多出的行会污染协议通道,少了说明有请求没被应答),实际 ${lines.length}`);
}

// ---- initialize ----
const init = byId.get(1);
if (!init || !init.result) fail("initialize 没有返回 result: " + JSON.stringify(init ?? null).slice(0, 200));
if (typeof init.result.protocolVersion !== "string" || init.result.protocolVersion.length === 0) {
  fail("initialize 的 result 缺 protocolVersion");
}
if (!init.result.serverInfo || typeof init.result.serverInfo.name !== "string" || !init.result.serverInfo.name) {
  fail("initialize 的 result 缺 serverInfo.name");
}

// ---- tools/list ----
const listed = byId.get(2);
const tools = listed && listed.result && Array.isArray(listed.result.tools) ? listed.result.tools : null;
if (!tools) fail("tools/list 没有返回 tools 数组: " + JSON.stringify(listed ?? null).slice(0, 200));
if (tools.length < 1) fail("tools/list 返回了空数组");
for (const t of tools) {
  if (!t.name || !t.description || !t.inputSchema) {
    fail("工具缺 name / description / inputSchema: " + JSON.stringify(t).slice(0, 200));
  }
  // MCP 规范:inputSchema.required 是 string[](可缺省)。Go 零必填工具的 nil slice
  // 会带上 "required":null — TS SDK 1.32 的 zod 校验拒收(Glama 构建检查实测
  // MCP error -32603 path tools.*.inputSchema.required)。本检查当初只查了键存在性,
  // 让 null 形状漏了过去;这里对着解析后的值断言。
  const req = t.inputSchema.required;
  if (req !== undefined && (!Array.isArray(req) || req.some((x) => typeof x !== "string"))) {
    fail(`${t.name} inputSchema.required 非字符串数组(实际: ${JSON.stringify(req)}): ` + JSON.stringify(t).slice(0, 200));
  }
}

// ---- resources/list、prompts/list、resources/templates/list:本服务没有这些,但要以列表应答 ----
// 目录站点的 introspection 会把这些 list 逐个调一遍;回 -32601 虽然合规,
// 却把「这个检查能不能过」押在对方实现怎么处理 method not found 上。
for (const [id, key, method] of [
  [3, "resources", "resources"],
  [4, "prompts", "prompts"],
  [5, "templates", "resources/templates"],
]) {
  const r = byId.get(id);
  if (!r || r.error != null || !r.result || !Array.isArray(r.result[key])) {
    fail(`${method}/list 应返回含 ${key} 数组的 result(不是 JSON-RPC error): ` + JSON.stringify(r ?? null).slice(0, 200));
  }
}

// ---- tools/call:没有 Relay 可达时必须以 MCP 的错误语义作答 ----
const called = byId.get(6);
if (!called) fail("tools/call 没有响应");
const answeredWithError = called.error != null || (called.result && called.result.isError === true);
if (!answeredWithError) fail("没有 Relay 时 tools/call 应返回 isError:true 或 JSON-RPC error: " + JSON.stringify(called).slice(0, 200));

// ---- stderr:允许有启动日志,不允许有崩溃 ----
const stderr = readFileSync(errFile, "utf8");
if (/panic:|fatal error:|goroutine \d+ \[running\]|Segmentation fault/.test(stderr)) {
  fail("stderr 出现崩溃迹象:\n" + stderr.slice(0, 400));
}

console.log(
  `PASS: initialize=${init.result.serverInfo.name}@${init.result.serverInfo.version ?? "?"} ` +
    `protocol=${init.result.protocolVersion} tools=${tools.length}; ` +
    `resources=${byId.get(3).result.resources.length} prompts=${byId.get(4).result.prompts.length} templates=${byId.get(5).result.templates.length}; ` +
    `no-relay tools/call => ${called.error != null ? "JSON-RPC error" : "isError result"}`,
);
