// reins CLI —— 统一命令行客户端,对接 Relay HTTP API。
//
// 用法:
//
//	reins [global flags] <command> [command flags]
//
// 全局 flag:
//
//	--relay   Relay 地址(默认 http://127.0.0.1:7780,可用 REINS_RELAY 环境变量)
//	--token   鉴权 token(可用 REINS_TOKEN 环境变量)
//
// 子命令:
//
//	agent list                      列出在线 Agent
//	task run    -a <agent> -t <type> [-c command | -s script | -f payload]
//	task list   [-n 20]            列出最近任务
//	task result <task-id>           查看任务结果
//	task cancel <task-id> [-a agent] 取消任务
//	file upload <local> <remote> -a <agent>   上传文件
//	file download <remote> <local> -a <agent> 下载文件
//	shell open  -a <agent>          打开交互式终端
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/V-T-V/reins/internal/uniq"
	"github.com/V-T-V/reins/proto"
)

// version 由 -ldflags 注入。
var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		// B6:区分退出码——exitError 携带语义化 code(被包过一层也算),否则默认 1
		fmt.Fprintf(os.Stderr, "reins: %v\n", err)
		os.Exit(exitCodeFor(err))
	}
}

// === 配置 ===

type config struct {
	relay    string // Relay HTTP 地址
	token    string // Authorization Bearer token
	output   string // 输出格式: text(默认) / json(机器可读)
	insecure bool   // 跳过 TLS 证书校验(自签证书场景)
	cacert   string // 自定义 CA 证书路径
}

// === 命令路由 ===

// run 解析全局 flag 并分派子命令。
//
// 任何一层 flag 集上的 -h / --help 都让 flag 包返回 ErrHelp(用法已由 Usage 打印)。
// 这不是错误:此前它被当成普通解析错误原样返回,`reins --help`、`reins task run -h`
// 都会打印「reins: flag: help requested」并以退出码 1 结束(`reins help` 才是 0)。
func run(args []string) (err error) {
	defer func() {
		if errors.Is(err, flag.ErrHelp) {
			err = nil
		}
	}()
	if len(args) == 0 {
		printUsage()
		return nil
	}

	// 解析全局 flag
	cfg := config{
		relay: getEnv("REINS_RELAY", "http://127.0.0.1:7780"),
		token: getEnv("REINS_TOKEN", ""),
	}
	global := flag.NewFlagSet("reins", flag.ContinueOnError)
	global.StringVar(&cfg.relay, "relay", cfg.relay, "Relay 地址")
	global.StringVar(&cfg.token, "token", cfg.token, "鉴权 token")
	global.StringVar(&cfg.output, "output", getEnv("REINS_OUTPUT", "text"), "输出格式: text/json")
	global.StringVar(&cfg.output, "o", getEnv("REINS_OUTPUT", "text"), "输出格式简写: text/json")
	// 日志实证(2026-09 ZCode 508 次调用):500 条手敲 --relay/--token/--insecure 前缀
	// (累计 3.6 万字符)——env 一次 export 终身有效,insecure/cacert 补齐 env 支持
	global.BoolVar(&cfg.insecure, "insecure", envBoolDefault("REINS_INSECURE"), "跳过 TLS 证书校验(自签证书;env REINS_INSECURE)")
	global.StringVar(&cfg.cacert, "cacert", getEnv("REINS_CACERT", ""), "自定义 CA 证书路径(自签 mTLS;env REINS_CACERT)")
	global.SetOutput(os.Stderr)
	global.Usage = func() { printUsage() }
	if err := global.Parse(args); err != nil {
		return err // flag 解析失败现在友好打印(Usage 已触发)
	}
	// P1-S9:--insecure 或 --cacert 配置 TLS 客户端
	applyTLSConfig(cfg)
	// P2:设置 JSON 输出模式
	jsonMode = cfg.output == "json"

	posArgs := global.Args()
	if len(posArgs) == 0 {
		printUsage()
		return nil
	}

	cmd := posArgs[0]
	switch cmd {
	case "agent":
		return cmdAgent(cfg, posArgs[1:])
	case "task":
		return cmdTask(cfg, posArgs[1:])
	case "rules":
		return cmdRules(cfg, posArgs[1:])
	case "batch":
		return cmdBatch(cfg, posArgs[1:])
	case "dag":
		return cmdDAG(cfg, posArgs[1:])
	case "file":
		return cmdFile(cfg, posArgs[1:])
	case "shell":
		return cmdShell(cfg, posArgs[1:])
	case "cron":
		return cmdCron(cfg, posArgs[1:])
	case "deploy":
		return cmdDeploy(cfg, posArgs[1:])
	case "tunnel":
		return cmdTunnel(cfg, posArgs[1:])
	case "update":
		return cmdUpdate(cfg, posArgs[1:])
	case "sysinfo":
		return cmdSysinfo(cfg, posArgs[1:])
	case "service":
		return cmdService(cfg, posArgs[1:])
	case "proc":
		return cmdProc(cfg, posArgs[1:])
	case "power":
		return cmdPower(cfg, posArgs[1:])
	case "monitor":
		return cmdMonitor(cfg, posArgs[1:])
	case "net":
		return cmdNet(cfg, posArgs[1:])
	case "logs":
		return cmdLogs(cfg, posArgs[1:])
	case "sync":
		return cmdSync(cfg, posArgs[1:])
	case "watch":
		return cmdWatch(cfg, posArgs[1:])
	case "exec":
		return cmdExec(cfg, posArgs[1:])
	case "tag":
		return cmdTag(cfg, posArgs[1:])
	case "events":
		return cmdEvents(cfg, posArgs[1:])
	case "topology", "topo":
		return cmdTopology(cfg, posArgs[1:])
	case "diagnose", "diag":
		return cmdDiagnose(cfg, posArgs[1:])
	case "compare":
		return cmdCompare(cfg, posArgs[1:])
	case "group":
		return cmdGroup(cfg, posArgs[1:])
	case "inventory":
		return cmdInventory(cfg, posArgs[1:])
	case "history":
		return cmdHistory(cfg, posArgs[1:])
	case "health-check", "healthcheck":
		return cmdHealthCheck(cfg, posArgs[1:])
	case "workflow":
		return cmdWorkflow(cfg, posArgs[1:])
	case "alert":
		return cmdAlert(cfg, posArgs[1:])
	case "find":
		return cmdFind(cfg, posArgs[1:])
	case "config":
		return cmdConfigMgmt(cfg, posArgs[1:])
	case "snapshot":
		return cmdSnapshot(cfg, posArgs[1:])
	case "completion":
		return cmdCompletion(cfg, posArgs[1:])
	case "status":
		return cmdStatus(cfg, posArgs[1:])
	case "bootstrap":
		return cmdBootstrap(cfg, posArgs[1:])
	case "rescue":
		return cmdRescue(cfg, posArgs[1:])
	case "version":
		if jsonMode {
			outputJSON(map[string]string{"name": "reins", "version": version})
			return nil
		}
		textln("reins", version)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("未知命令: %s", cmd)
	}
}

// === agent 子命令 ===

func cmdAgent(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins agent <list|revoke|enroll-token> [args]")
	}
	switch args[0] {
	case "list", "ls":
		return agentList(cfg, args[1:])
	case "revoke":
		return agentRevoke(cfg, args[1:])
	case "enroll-token", "enroll":
		return agentEnroll(cfg, args[1:])
	default:
		return fmt.Errorf("未知 agent 子命令: %s (可用: list revoke enroll-token)", args[0])
	}
}

func agentList(cfg config, args []string) error {
	// B4:支持位置参数作 tag 过滤(客户端过滤,因 Relay 无对应端点)
	tagFilter := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			tagFilter = a
			break
		}
	}

	type agentInfo struct {
		AgentID      string            `json:"agent_id"`
		Hostname     string            `json:"hostname"`
		OS           string            `json:"os"`
		Version      string            `json:"version"`
		Capabilities []string          `json:"capabilities"`
		Tags         map[string]string `json:"tags"`
		OnlineSince  int64             `json:"online_since"`
	}
	var resp struct {
		Agents []agentInfo `json:"agents"`
		Count  int         `json:"count"`
	}
	if err := apiGet(cfg, "/api/agents", &resp); err != nil {
		return err
	}

	// 客户端 tag 过滤
	filtered := resp.Agents
	if tagFilter != "" {
		filtered = nil
		for _, a := range resp.Agents {
			if matchTag(a.Tags, tagFilter) {
				filtered = append(filtered, a)
			}
		}
	}

	// P2:JSON 输出模式(脚本可解析)
	if jsonMode {
		outputJSON(map[string]any{"agents": filtered, "count": len(filtered)})
		return nil
	}

	if len(filtered) == 0 {
		if tagFilter != "" {
			return errNotFound("无匹配 tag=" + tagFilter + " 的在线 Agent")
		}
		textln("暂无在线 Agent")
		return nil
	}
	textf("%-24s %-20s %-12s %-12s %s\n", "AGENT ID", "HOSTNAME", "OS", "VERSION", "CAPS")
	textln(strings.Repeat("-", 100))
	for _, a := range filtered {
		onlineSince := "—"
		if a.OnlineSince > 0 {
			onlineSince = time.UnixMilli(a.OnlineSince).Format("15:04:05")
		}
		tagsStr := ""
		if len(a.Tags) > 0 {
			var parts []string
			for k, v := range a.Tags {
				parts = append(parts, k+"="+v)
			}
			tagsStr = " [" + strings.Join(parts, ",") + "]"
		}
		textf("%-24s %-20s %-12s %-12s %s%s (在线自 %s)\n",
			a.AgentID, a.Hostname, a.OS, a.Version,
			strings.Join(a.Capabilities, ","), tagsStr, onlineSince)
	}
	textf("\n共 %d 个在线\n", len(filtered))
	return nil
}

// matchTag 检查 agent tags 是否匹配过滤器。
// filter 格式:"key=value" 精确匹配,或 "value" 匹配任意 key 的 value。
func matchTag(tags map[string]string, filter string) bool {
	if idx := strings.Index(filter, "="); idx > 0 {
		k := filter[:idx]
		v := filter[idx+1:]
		return tags[k] == v
	}
	for _, v := range tags {
		if v == filter {
			return true
		}
	}
	return false
}

// === task 子命令 ===

func cmdTask(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins task <run|list|result|cancel|batch> [flags]")
	}
	switch args[0] {
	case "run":
		return taskRun(cfg, args[1:])
	case "stream", "live", "follow":
		return taskStream(cfg, args[1:])
	case "list", "ls":
		return taskList(cfg, args[1:])
	case "result", "get":
		return taskResult(cfg, args[1:])
	case "cancel":
		return taskCancel(cfg, args[1:])
	case "batch":
		return taskBatch(cfg, args[1:])
	default:
		return fmt.Errorf("未知 task 子命令: %s (可用: run list result cancel batch)", args[0])
	}
}

func taskRun(cfg config, args []string) error {
	fs := flag.NewFlagSet("task run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "用法: reins task run -a <agent> [-t type] [--timeout 秒] [-c command | -s script | -f payload] [--idem key] [--no-wait]")
		fmt.Fprintln(os.Stderr, "  复杂命令(含 $/引号/反引号)请写本地 .ps1 后用 -s <文件路径> 执行:自动加 BOM/UTF-8 头并写远端临时文件,规避内联转义与编码问题")
		fs.PrintDefaults()
	}
	agentID := fs.String("a", "", "目标 Agent ID(必填)")
	taskType := fs.String("t", "powershell", "任务类型: powershell/script/file/screenshot/browse/guiclick")
	payloadFile := fs.String("f", "", "从文件读取 JSON payload(与 -c/-s 互斥)")
	command := fs.String("c", "", "PowerShell 命令(快捷方式;复杂命令建议改用 -s 脚本文件)")
	script := fs.String("s", "", "脚本内容或本地脚本文件路径(推荐:ps1 自动 BOM+UTF-8 头+远端临时文件执行)")
	langFlag := fs.String("lang", "", "脚本语言(ps1/bat/sh;默认按目标 Agent OS 自动:windows→ps1,linux/macOS→sh)")
	timeout := fs.Int("timeout", 60, "任务超时秒数(超时后 Agent 杀整棵进程树)")
	idemKey := fs.String("idem", "", "幂等键(防重复执行,默认按内容自动生成)")
	noWait := fs.Bool("no-wait", false, "不等待结果,只返回 task_id")
	rulesAck := fs.String("rules-ack", "", "项目规则回执(Agent 开启 rules_gate 时必须;默认自动:本地 .reins/rules.md 或 rules read 缓存)")
	noRules := fs.Bool("no-rules", false, "跳过本地 .reins/rules.md 自动加载(远端门禁仍会校验)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// 日志实证(2026-09 ZCode 508 次调用):`-s` 不带 `-t` 时报
	// "powershell 任务需要 -c"三连挫败——-s 语义自明,自动推断 script 类型;
	// script 类默认超时 60→120s(与 deploy PlayStep 的 script 默认对齐,
	// 日志 15 次超时失败多为 script 类任务)。
	typeGiven, timeoutGiven := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "t":
			typeGiven = true
		case "timeout":
			timeoutGiven = true
		}
	})
	*taskType, *timeout = inferScriptDefaults(typeGiven, timeoutGiven, *taskType, *script, *command, *payloadFile, *timeout)

	if *agentID == "" {
		return errors.New("-a <agent_id> 必填")
	}
	if !proto.IsValidTaskType(*taskType) {
		// 使用会话实证:`-t 30` 被误当任务类型报"未知任务类型",用户实际想设超时。
		if _, convErr := strconv.Atoi(*taskType); convErr == nil {
			return fmt.Errorf("未知任务类型: %s —— -t 是任务类型,设置超时请用 -timeout <秒> (可用类型: powershell script file screenshot browse guiclick)", *taskType)
		}
		return fmt.Errorf("未知任务类型: %s (可用: powershell script file screenshot browse guiclick)", *taskType)
	}

	// 反模式实时引导(不阻断,只提示):见 detectFileAntiPattern 注释
	if path, local := detectFileAntiPattern(*taskType, *command); path != "" {
		if local {
			fmt.Fprintf(os.Stderr, "⚠️  检测到 -File 反模式且 %s 是本地文件:改用 `task run -a %s -t script -s %s --timeout N`\n", path, *agentID, path)
			fmt.Fprintf(os.Stderr, "   script 通道自动处理 BOM/编码/上传/执行,免四层引号转义(内联模式的 ParserError 主因)\n")
		} else {
			fmt.Fprintf(os.Stderr, "⚠️  检测到 -File 反模式(%s 为远端路径):请确认已上传到 Agent 允许根目录;\n", path)
			fmt.Fprintf(os.Stderr, "   本地脚本建议直接 `-t script -s <本地路径>` 一步完成上传+执行\n")
		}
	}

	// lang 选择优先级:显式 -lang > 目标 Agent OS 推断 > 文件扩展名(.bat/.cmd) > ps1 默认。
	// 2026-10-27 WSL 实测改进:此前裸 task run -t script -s 对 linux agent 也默认 ps1,
	// Agent 报"lang=ps1 仅在 Windows 上可用"才知要手动传 lang=sh(错误信息指引了正解,
	// 但本就该自动)。usesShDialect 查询失败返回 false → 回退 ps1 旧行为,向后兼容。
	langSel := *langFlag
	if langSel == "" && usesShDialect(cfg, *agentID) {
		langSel = "sh"
	}
	payload, err := buildPayload(*taskType, *command, *script, *payloadFile, langSel)
	if err != nil {
		return err
	}

	// P2-#10:幂等键默认按 (agent,type,payload-hash) 生成,保证重试不重复执行。
	// 使用会话实证(2026-08):纯内容 hash 使"重跑同一条命令"命中 Agent 端幂等
	// 缓存(2h TTL)回放旧结果,运维被迫手工给 --idem 加时间戳后缀绕过。
	// 掺入纳秒时间戳:每次 CLI 调用都是新的执行意图;同一进程内网络重试
	// (apiPostRetry) 复用已生成的同一 key,重试安全语义不变。
	if *idemKey == "" {
		*idemKey = defaultIdemKey(*agentID, *taskType, payload)
	}

	// 纳秒戳(uniqueNano):此前是毫秒戳——第四轮把其余命令都换成了 uniqueNano,这一处漏了。Windows 上系统时间
	// 隔一阵才走一格,背靠背跑两条 `task run` 会拿到同一个 ID,Relay 对重复的 task_id 回 409。
	taskID := "cli-" + *taskType + "-" + fmt.Sprint(uniqueNano())
	// 项目规则 ack:显式 > 本地 .reins/rules.md(打印全文,AI 上下文可见)>
	// rules read 缓存。--no-rules 仅跳过自动来源,显式 --rules-ack 仍生效。
	ack := *rulesAck
	if !*noRules {
		ack = resolveRulesAck(*agentID, *rulesAck, true)
	}
	body := taskSubmitBody{
		TaskID:         taskID,
		Type:           *taskType,
		AgentID:        *agentID,
		Payload:        payload,
		Timeout:        *timeout,
		IdempotencyKey: *idemKey,
		RulesAck:       ack,
	}

	var resp struct {
		TaskID  string `json:"task_id"`
		Status  string `json:"status"`
		AgentID string `json:"agent_id"`
		Message string `json:"message,omitempty"`
	}
	// C3:任务提交带 idemKey,网络抖动可安全重试
	if err := apiPostRetry(cfg, "/api/tasks", body, &resp, 2); err != nil {
		return err
	}

	if jsonMode {
		// JSON 模式:早退分支(不等待/离线缓存)输出单条 JSON;终态输出由 waitResult 负责
		if *noWait || (resp.Status == proto.StatusPending && resp.Message != "") {
			out := map[string]any{"task_id": resp.TaskID, "agent_id": resp.AgentID, "status": resp.Status, "idem_key": *idemKey}
			if resp.Message != "" {
				out["message"] = resp.Message
			}
			outputJSON(out)
			return nil
		}
	} else {
		textf("task_id:  %s\n", resp.TaskID)
		textf("agent_id: %s\n", resp.AgentID)
		textf("status:   %s\n", resp.Status)
		textf("idem_key: %s\n", *idemKey)
		if resp.Message != "" {
			textf("message:  %s\n", resp.Message)
		}
		if *noWait {
			return nil
		}
		if resp.Status == proto.StatusPending && resp.Message != "" {
			textln("\nAgent 离线,任务已缓存。上线后自动投递。")
			return nil
		}
		textf("\n等待结果...")
	}
	// P2-#11:waitResult 现在监听 SIGINT,可 Ctrl+C 中断
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done, err := waitResult(ctx, cfg, taskID, *timeout)
	if err != nil {
		return err
	}
	if !done {
		// B7:超时/中断时任务可能仍在 Agent 上运行,用 exitTimeout(3) 与任务失败区分
		return errWaitTimeout("等待被中断或超时,任务可能仍在运行,可用 `reins task result " + taskID + "` 稍后查询")
	}
	// B6:任务执行失败用 exitTaskFail(2) 与 CLI 自身错误区分
	if taskFailed {
		return errTaskFailed("任务执行失败")
	}
	return nil
}

// taskFailed 由 waitResult 设置,供 taskRun 判断是否返回任务失败退出码。
var taskFailed bool

// resultSink 非 nil 时,waitResult 在 JSON 模式下拿到结果不打印、交给它。deploy run 的每一步都走 waitResult:
// 修前 JSON 模式下每一步各打一份 {"result": …},两步以上的 playbook 在 stdout 上是好几份 JSON 拼在一起;
// 现在整份部署结果由 deployRun 汇总成一份文档(2026-12-26,第五轮第三十二批)。
var resultSink func(taskID string, res *proto.TaskResult)

// defaultIdemKey 生成 CLI 默认幂等键:内容 hash(可读指纹) + 单调纳秒戳(唯一性)。
// 时间戳保证每次 CLI 调用都是新执行意图,不命中 Agent 端幂等缓存;
// hash 前缀保留内容指纹,便于在任务列表中人工识别。
func defaultIdemKey(agentID, taskType string, payload []byte) string {
	h := sha256.Sum256(append([]byte(agentID+"|"+taskType+"|"), payload...))
	return fmt.Sprintf("cli-%x-%d", h[:8], uniqueNano())
}

// uniqueNano 返回严格递增的纳秒戳(实现挪到了 internal/uniq——Relay 侧的任务 ID 也用它):
// Windows time.Now 连续调用可能返回相同时刻(实测同值),裸的 UnixNano 拼出来的 ID 会撞。
// 做成变量是为了测试能换成钉住的序列。
var uniqueNano = uniq.Nano

// inferScriptDefaults -s 单独出现(未显式 -t)时自动推断 script 任务类型,
// 且默认超时 60→120s(deploy PlayStep 同款)。显式 -t/--timeout 永远优先。
func inferScriptDefaults(typeGiven, timeoutGiven bool, taskType, script, command, payloadFile string, timeout int) (string, int) {
	if typeGiven || script == "" || command != "" || payloadFile != "" {
		return taskType, timeout
	}
	if taskType != proto.TaskScript {
		taskType = proto.TaskScript
	}
	if !timeoutGiven && timeout == 60 {
		timeout = 120
	}
	return taskType, timeout
}

func buildPayload(taskType, command, script, payloadFile, agentLang string) (json.RawMessage, error) {
	// -f 文件优先
	if payloadFile != "" {
		data, err := os.ReadFile(payloadFile)
		if err != nil {
			return nil, fmt.Errorf("读取 payload 文件失败: %w", err)
		}
		if !json.Valid(data) {
			return nil, errors.New("payload 文件不是合法 JSON")
		}
		return data, nil
	}

	switch taskType {
	case "powershell":
		var cmd string
		if command != "" {
			cmd = command
		}
		if cmd == "" {
			return nil, errors.New("powershell 任务需要 -c <command>")
		}
		return json.Marshal(proto.PowerShellTask{Command: cmd})

	case "script":
		if script == "" {
			return nil, errors.New("script 任务需要 -s <脚本内容或文件路径>")
		}
		content := script
		if fi, err := os.Stat(script); err == nil && !fi.IsDir() {
			data, err := os.ReadFile(script)
			if err != nil {
				return nil, fmt.Errorf("读取脚本文件失败: %w", err)
			}
			content = string(data)
		} else if looksLikeLocalPath(script) {
			// 防呆:参数是路径形态但文件不存在(打错/Temp 被清理),原语义
			// 会把整条路径字符串当脚本文本发到远端,PowerShell 报 ParserError
			// 才发现(2026-08-31 loan-kiosk 会话实证)。硬错误就地拦截。
			return nil, fmt.Errorf("-s 看起来是本地文件路径但文件不存在: %q\n"+
				"  检查:路径是否打错/Temp 脚本已被系统清理需重建;\n"+
				"  若确要执行字面脚本内容,内容不应以盘符/斜杠/.\\/ 开头", script)
		}
		lang := "ps1"
		if strings.HasSuffix(script, ".bat") || strings.HasSuffix(script, ".cmd") {
			lang = "bat"
		}
		if agentLang != "" {
			lang = agentLang // 显式 -lang 或按目标 OS 的推断,优先于扩展名与 ps1 默认
		}
		return json.Marshal(proto.ScriptTask{Lang: lang, Content: content})

	default:
		return nil, fmt.Errorf("任务类型 %s 需要 -f <payload.json> 提供完整 JSON", taskType)
	}
}

// looksLikeLocalPath 判断 -s 参数是否"整体长得像本地文件路径":
// 单行且以 盘符:\ / .\ ..\ 等路径前缀开头。多行内容(真脚本文本)
// 天然不命中;Write-Host "C:\x" 之类命令也不命中(不以路径前缀开头)。
func looksLikeLocalPath(s string) bool {
	if s == "" || strings.ContainsAny(s, "\n\r") || len(s) > 1024 {
		return false
	}
	if len(s) >= 3 && s[1] == ':' && (s[2] == '\\' || s[2] == '/') {
		return true // C:\ / C:/
	}
	if s[0] == '\\' || s[0] == '/' {
		return true // \server\share / /unix/abs
	}
	for _, p := range []string{"./", ".\\", "../", "..\\"} {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// waitResult 等待任务终态:SSE 事件推送优先(快任务省去最长 1s 轮询周期,
// 日志实证任务多为亚秒级完成却要等轮询对齐),1s 轮询兜底(SSE 断连/事件
// 丢失/cancelled 类无 result 事件的终态仍可靠)。
// 返回 (true, nil) 表示拿到终态; (false, nil) 表示被中断或超时(已在 stderr 提示)。
//
// taskFailed 在这里清零再按本次结果置位。此前只有失败分支写它、成功分支不动:同进程里
// 多次等待(deploy 步骤的 retry、多步 playbook)时,上一次失败的标记会留给下一次——
// 重试明明成功,runTaskSync 仍按 taskFailed 判「任务失败」,部署中止。
func waitResult(ctx context.Context, cfg config, taskID string, timeout int) (bool, error) {
	taskFailed = false
	deadline := time.Now().Add(time.Duration(timeout+10) * time.Second)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	sseCh := subscribeTaskResult(ctx, cfg, taskID)

	for {
		select {
		case <-ctx.Done():
			if !jsonMode {
				textln("\n已中断")
			}
			return false, nil
		case res := <-sseCh:
			// SSE 即时通道:结果事件推送到达(快任务省去最长 1s 的轮询周期;
			// 轮询兜底仍保留,防 SSE 断连/事件丢失)
			if jsonMode {
				if resultSink == nil {
					status := proto.StatusFailed
					if res.Success {
						status = proto.StatusCompleted
					}
					outputJSON(map[string]any{"task_id": taskID, "status": status, "result": res})
				} else {
					resultSink(taskID, res)
				}
				taskFailed = !res.Success
				return true, nil
			}
			textln()
			printResult(res)
			taskFailed = !res.Success
			return true, nil
		case <-ticker.C:
			if time.Now().After(deadline) {
				if !jsonMode {
					textln("\n等待超时")
				}
				return false, nil
			}
			var resp struct {
				Task *struct {
					Status string `json:"status"`
				} `json:"task"`
				Result *proto.TaskResult `json:"result"`
			}
			if err := apiGet(cfg, "/api/tasks/"+url.PathEscape(taskID), &resp); err != nil {
				if !jsonMode {
					textp(".")
				}
				continue
			}
			if resp.Task == nil {
				if !jsonMode {
					textp(".")
				}
				continue
			}
			if jsonMode && resultSink != nil {
				// 结果交给调用方(deploy run 把每一步收进自己的那份文档),不单独打印
				resultSink(taskID, resp.Result)
				taskFailed = resp.Task.Status == proto.StatusFailed
				return true, nil
			}
			switch resp.Task.Status {
			case proto.StatusCompleted:
				if jsonMode {
					outputJSON(map[string]any{"task_id": taskID, "status": resp.Task.Status, "result": resp.Result})
					return true, nil
				}
				textln()
				printResult(resp.Result)
				return true, nil
			case proto.StatusFailed:
				if jsonMode {
					outputJSON(map[string]any{"task_id": taskID, "status": resp.Task.Status, "result": resp.Result})
					taskFailed = true
					return true, nil
				}
				textln()
				printResult(resp.Result)
				taskFailed = true // B6:标记任务失败,taskRun 据此返回 exitTaskFail
				return true, nil
			case proto.StatusCancelled:
				if jsonMode {
					outputJSON(map[string]any{"task_id": taskID, "status": resp.Task.Status, "result": nil})
					return true, nil
				}
				textln("\n任务已取消")
				return true, nil
			default:
				if !jsonMode {
					textp(".")
				}
			}
		}
	}
}

// subscribeTaskResult 订阅 relay SSE,过滤 task_id 匹配的 task_result 事件。
// 事件到达即推入 channel(缓冲 1);连接失败/流结束静默退出——轮询兜底仍在。
func subscribeTaskResult(ctx context.Context, cfg config, taskID string) <-chan *proto.TaskResult {
	ch := make(chan *proto.TaskResult, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, "GET", cfg.relay+"/api/events", nil)
		if err != nil {
			return
		}
		if cfg.token != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.token)
		}
		req.Header.Set("Accept", "text/event-stream")
		resp, err := streamingClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		scanner := newSSEScanner(resp.Body)
		for {
			ev, err := scanner.Next()
			if err != nil {
				return
			}
			if ev.event != proto.TypeTaskResult {
				continue
			}
			var outer struct {
				AgentID string          `json:"agent_id"`
				Data    json.RawMessage `json:"data"`
			}
			if json.Unmarshal(ev.data, &outer) != nil {
				continue
			}
			var res proto.TaskResult
			if json.Unmarshal(outer.Data, &res) != nil || res.TaskID != taskID {
				continue
			}
			select {
			case ch <- &res:
			default:
			}
			return
		}
	}()
	return ch
}

func printResult(r *proto.TaskResult) {
	if r == nil {
		textln("结果为空")
		return
	}
	// P2: 过滤 PowerShell CLIXML 噪音(stderr 中的 #< CLIXML ... <Objs> 块)
	stdout := filterCLIXML(r.Stdout)
	stderr := filterCLIXML(r.Stderr)
	textf("\n=== 任务结果 ===\n")
	textf("成功:      %v\n", r.Success)
	textf("退出码:    %d\n", r.ExitCode)
	textf("耗时:      %d ms\n", r.Duration)
	if stdout != "" {
		textf("--- stdout ---\n%s\n", stdout)
	}
	if stderr != "" {
		textf("--- stderr ---\n%s\n", stderr)
	}
	if r.Error != "" {
		textf("错误:      %s\n", r.Error)
	}
	if len(r.Data) > 0 && string(r.Data) != "null" {
		textf("数据:      %s\n", string(r.Data))
	}
	if h := resultFailureHint(stdout, stderr, r.Error); h != "" {
		textf("--- 建议 ---\n%s\n", h)
	}
}

// envBoolDefault 环境变量布尔默认值(非空即 true,与 REINS_NO_DIRECT 同语义)。
func envBoolDefault(key string) bool { return os.Getenv(key) != "" }

// detectFileAntiPattern 检测 "-c ... -File xxx.ps1" 反模式。
// 日志实证(2026-09 ZCode 508 次调用,12% 失败率的最大来源):高频写法
// task run -t powershell -c "powershell -File 远端.ps1" ——四层引号转义在
// PS 5.1 下 ParserError + 路径策略 403 + 60s 默认超时三连坑,而 -t script -s
// 本地文件一步到位(自动 BOM/上传/执行,免转义)。返回 (脚本路径, 是否本地文件)。
func detectFileAntiPattern(taskType, command string) (string, bool) {
	if taskType != proto.TaskPowerShell || command == "" {
		return "", false
	}
	m := regexp.MustCompile(`(?i)-file\s+"?([^"\s]+\.ps1)"?`).FindStringSubmatch(command)
	if m == nil {
		return "", false
	}
	path := strings.ReplaceAll(m[1], `\\`, `\`)
	if _, err := os.Stat(path); err == nil {
		return path, true
	}
	return path, false
}

// resultFailureHint 按失败特征给出可执行建议(高频坑位,日志实证)。
func resultFailureHint(stdout, stderr, errMsg string) string {
	all := stdout + "\n" + stderr + "\n" + errMsg
	switch {
	case strings.Contains(all, "reins hint: "):
		// Agent 已经按这一条语法错误给了具体提示(stderr 里),不再叠一条通用的
		return ""
	case strings.Contains(all, "ParserError") || strings.Contains(all, "表达式或语句中") || strings.Contains(all, "reins syntax error: "):
		return "脚本在远端 PS 5.1 报语法错误(最常见:嵌套引号被吃)。\n把命令写进本地 .ps1 后用 `-t script -s <文件>` 执行:自动 BOM/UTF-8,免转义。"
	case strings.Contains(all, "路径策略拒绝"):
		return "目标路径不在 Agent 允许根目录内。上传/写文件请用 workspace 路径,或在 Agent 配置 allowed_roots 追加目标根。"
	case strings.Contains(all, "被另一个传输占用"):
		return "同路径有未完结传输会话(约 2 分钟自动清扫)。稍等重试,或换临时文件名。"
	case strings.Contains(errMsg, "超时") || strings.Contains(all, "等待被中断或超时"):
		return "任务超过时限被杀。长任务(安装/构建/扫描)请加 `--timeout <秒>`(默认 60)。"
	}
	return ""
}

// P2-#9:task list 直接 decode 到结构化类型,去除 marshal/unmarshal 往返
// B1:支持 --status / --agent / --type 客户端过滤(Relay 无服务端过滤)
func taskList(cfg config, args []string) error {
	fs := flag.NewFlagSet("task list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	limit := fs.Int("n", 20, "返回条数")
	statusFilter := fs.String("status", "", "按状态过滤: pending/dispatched/acknowledged/completed/failed/cancelled")
	agentFilter := fs.String("agent", "", "按 Agent ID 过滤")
	typeFilter := fs.String("type", "", "按任务类型过滤")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var resp struct {
		Tasks   []taskListItem `json:"tasks"`
		Count   int            `json:"count"`
		Enabled bool           `json:"enabled"`
	}
	// 扩大查询以补偿客户端过滤的样本损失
	queryLimit := *limit
	if *statusFilter != "" || *agentFilter != "" || *typeFilter != "" {
		queryLimit *= 5 // 多取 5 倍样本再过滤
	}
	if err := apiGet(cfg, "/api/tasks?limit="+strconv.Itoa(queryLimit), &resp); err != nil {
		return err
	}
	if !resp.Enabled && !jsonMode {
		textln("任务持久化未启用(Relay 未配置 store)")
		return nil
	}

	// 客户端过滤
	filtered := resp.Tasks[:0:0]
	for _, t := range resp.Tasks {
		if *statusFilter != "" && t.Status != *statusFilter {
			continue
		}
		if *agentFilter != "" && t.Request.AgentID != *agentFilter {
			continue
		}
		if *typeFilter != "" && t.Request.Type != *typeFilter {
			continue
		}
		filtered = append(filtered, t)
	}
	// 截断到用户请求的 limit
	if len(filtered) > *limit {
		filtered = filtered[:*limit]
	}

	// JSON 输出模式(脚本可解析;与 agent list/task result 的 jsonMode 行为一致)
	if jsonMode {
		outputJSON(map[string]any{"tasks": filtered, "count": len(filtered), "enabled": resp.Enabled})
		return nil
	}

	filterDesc := ""
	if *statusFilter != "" || *agentFilter != "" || *typeFilter != "" {
		var parts []string
		if *statusFilter != "" {
			parts = append(parts, "status="+*statusFilter)
		}
		if *agentFilter != "" {
			parts = append(parts, "agent="+*agentFilter)
		}
		if *typeFilter != "" {
			parts = append(parts, "type="+*typeFilter)
		}
		filterDesc = " (过滤: " + strings.Join(parts, ",") + ")"
	}
	textf("最近 %d 条任务(共 %d)%s:\n", len(filtered), resp.Count, filterDesc)
	textf("%-40s %-14s %-24s %-12s %s\n", "TASK ID", "TYPE", "AGENT", "STATUS", "CREATED")
	textln(strings.Repeat("-", 110))
	for _, t := range filtered {
		ts := time.UnixMilli(t.CreatedAt).Format("01-02 15:04:05")
		textf("%-40s %-14s %-24s %-12s %s\n",
			t.Request.TaskID, t.Request.Type, t.Request.AgentID, t.Status, ts)
	}
	return nil
}

// taskListItem 是 task list 的响应项(也用于客户端过滤)。
type taskListItem struct {
	Request struct {
		TaskID  string `json:"task_id"`
		Type    string `json:"type"`
		AgentID string `json:"agent_id"`
	} `json:"request"`
	Status    string `json:"status"`
	CreatedAt int64  `json:"created_at"`
}

func taskResult(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins task result <task-id> [--watch]")
	}
	taskID := args[0]
	fs := flag.NewFlagSet("task result", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	watch := fs.Bool("watch", false, "持续轮询直到任务终态(长任务跟踪)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	if *watch {
		// B2:轮询直到终态(P2-#11 同 task run:Ctrl+C 可中断)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return taskResultWatch(cfg, taskID, ctx)
	}

	// 单次查询
	var resp struct {
		Task *struct {
			Status string `json:"status"`
		} `json:"task"`
		Result *proto.TaskResult `json:"result"`
	}
	if err := apiGet(cfg, "/api/tasks/"+url.PathEscape(taskID), &resp); err != nil {
		return err
	}
	if resp.Task == nil {
		return errNotFound("任务不存在: " + taskID)
	}
	// P2:JSON 输出
	if jsonMode {
		outputJSON(map[string]any{"task": resp.Task, "result": resp.Result})
		return nil
	}
	textf("状态: %s\n", resp.Task.Status)
	printResult(resp.Result)
	return nil
}

// taskResultWatch 跟踪一个已经提交的任务直到终态(默认跟 1 小时)。ctx 被取消 = 用户 Ctrl+C 中断。
//
// 退出码跟着结局走(2026-12-26 起,第五轮第三十批;和 task run 等结果时一致):任务失败 → 2「任务执行失败」;
// 跟踪被中断或超时 → 3(任务可能还在跑);成功 → 0。此前一律返回 nil、退出码 0。
// JSON 模式下不打「跟踪 …」那一行:stdout 只留结果文档(以前前面混着一行文本,整段不是合法 JSON)。
func taskResultWatch(cfg config, taskID string, ctx context.Context) error {
	if !jsonMode {
		textf("跟踪 task=%s (Ctrl+C 中止)...\n", taskID)
	}
	done, err := waitResult(ctx, cfg, taskID, 3600)
	if err != nil {
		return err
	}
	if !done { // 中断或超时:waitResult 已经打过「已中断 / 等待超时」,这里只定退出码
		return errWaitTimeout("跟踪被中断或超时,任务可能仍在运行,可用 `reins task result " + taskID + "` 稍后查询")
	}
	if taskFailed {
		return errTaskFailed("任务执行失败")
	}
	return nil
}

func taskCancel(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins task cancel <task-id> [-a agent_id]")
	}
	taskID := args[0]
	fs := flag.NewFlagSet("task cancel", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	agentID := fs.String("a", "", "Agent ID(可选,从 store 推断)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	body := map[string]string{
		"task_id":  taskID,
		"agent_id": *agentID,
		"reason":   "cli cancelled",
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := apiPost(cfg, "/api/tasks/cancel", body, &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp)
		return nil
	}
	textf("已取消: %s (status=%s)\n", resp.TaskID, resp.Status)
	return nil
}

// === file 子命令 ===

func cmdFile(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins file <upload|download> [args]")
	}
	// Phase1 直连开关(--no-direct / REINS_NO_DIRECT),剥离后不进位置参数
	args = applyDirectFlag(args)
	lastXfer = xferOutcome{}
	var err error
	switch args[0] {
	case "upload", "up":
		err = fileUpload(cfg, args[1:])
	case "download", "down", "dl":
		err = fileDownload(cfg, args[1:])
	default:
		return fmt.Errorf("未知 file 子命令: %s (可用: upload download)", args[0])
	}
	// JSON 模式:传完了在 stdout 上给一份结局(进度和提示都在 stderr)。下载到 stdout(目标写 `-`)的除外——
	// 那个 stdout 是文件内容本身。
	if err == nil && jsonMode && lastXfer.Direction != "" {
		outputJSON(lastXfer)
	}
	return err
}

// P0-#1:上传用 TeeReader 边读边算 hash,只读一次文件
// P0-#3:URL 参数用 QueryEscape 编码
// A7:支持 - 作为 localPath,从 stdin 读(管道: cat f | reins file upload -a x - remote)
//
// FT 分片上传:文件 > chunkThreshold(50MB)时自动走分片模式:
//   - 切成 chunkSize(10MB)的独立分片
//   - 每片用现有 upload 端点传到 <name>.ftpart<NN>
//   - 已传的分片跳过(断点续传,查目标机文件是否存在)
//   - 全部传完后发 powershell 合并 + 校验 SHA256
//
// 解决单请求传 1GB 经 nginx 504 超时的问题。
func fileUpload(cfg config, args []string) error {
	cfg, agentID, localPath, remotePath, aerr := fileArgs(cfg, args,
		"用法: reins file upload -a <agent> [--concurrency N] [--chunk-size 10M] [--chunk-retry 3] <local-path|-> <remote-path>")
	if aerr != nil {
		return aerr
	}
	if agentID == "" {
		return errors.New("-a <agent_id> 必填")
	}

	// 管道模式不支持分片(stdin 无大小)
	if localPath != "-" {
		if fi, err := os.Stat(localPath); err == nil && fi.Size() > chunkThreshold {
			return fileUploadChunked(cfg, agentID, localPath, remotePath, fi.Size())
		}
	}

	// Phase1 直连优先:非管道模式先试直连(Agent 开启 xfer_listen 且同网段可达时
	// 字节流不过 Relay,千兆线速;失败自动回落下方中继路径,上传 .part 续传天然衔接)
	if !noDirectMode && !directDisabled.Load() && localPath != "-" {
		err := tryDirectUploadFile(cfg, agentID, localPath, remotePath)
		switch {
		case err == nil:
			return nil
		case isExitFinalRefusal(err):
			return err // 策略拦截 / 文件不存在是终态:中继路径同样会被 Agent 拒,直接上报
		case !errors.Is(err, errDirectUnavailable):
			fmt.Fprintf(os.Stderr, "⚠️  直连上传失败(%v),回落中继路径\n", err)
		}
	}

	// 管道模式:localPath == "-" 从 stdin 读
	var (
		f         io.ReadCloser
		totalSize int64
		err       error
	)
	if localPath == "-" {
		f = io.NopCloser(os.Stdin)
		totalSize = -1 // 未知大小,进度条降级
		textln("(从 stdin 读取)")
	} else {
		fi, err := os.Stat(localPath)
		if err != nil {
			return fmt.Errorf("本地文件不存在: %w", err)
		}
		totalSize = fi.Size()
		f, err = os.Open(localPath)
		if err != nil {
			return err
		}
	}
	defer f.Close()

	// 边读边算 hash + 进度:TeeReader 同时喂给 hasher 和 progressReader
	hasher := sha256.New()
	var tee io.Reader
	if totalSize > 0 {
		pr := &progressReader{r: f, total: totalSize, label: "上传"}
		tee = io.TeeReader(pr, hasher)
	} else {
		// 管道模式无 totalSize,progressReader 会降级显示已读字节
		pr := &progressReader{r: f, total: -1, label: "上传"}
		tee = io.TeeReader(pr, hasher)
	}

	transferID := "xfer-" + fmt.Sprint(uniqueNano())
	q := url.Values{}
	q.Set("agent_id", agentID)
	q.Set("path", remotePath)
	q.Set("transfer_id", transferID)
	// FT 修复:大文件经 nginx 反代时 Content-Length 会卡死(nginx 对超大 CL 处理异常)。
	// 改用 chunked encoding(req.ContentLength=-1)+ 通过 query 显式传 size,
	// Relay 端优先读 query.size 作为文件大小。
	if totalSize > 0 {
		q.Set("size", fmt.Sprintf("%d", totalSize))
	}
	// P2-11:非管道模式预计算整文件 SHA256 随 query 下发——Agent 侧收完即比对,
	// 损坏当场拒绝(删 .part 回 500)而非事后发现(彼时损坏文件已被 rename 成
	// 正式文件留在目标位置)。管道模式(-)stdin 只能读一遍,无法预计算,
	// 维持响应回传 sha256 的事后比对兜底。
	if localPath != "-" {
		preSHA, shaErr := computeFileSHA256(localPath)
		if shaErr != nil {
			return fmt.Errorf("预计算 SHA256 失败: %w", shaErr)
		}
		q.Set("sha256", preSHA)
	}
	u := cfg.relay + "/api/transfer/upload?" + q.Encode()

	if !syncQuiet.Load() {
		textf("上传 %s → %s:%s\n", localPath, agentID, remotePath)
	}

	req, err := http.NewRequest("POST", u, tee)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.token)
	// FT 修复:强制 chunked(不设 ContentLength),避免大 CL 经 nginx 卡死。
	// Go http client 对 NewRequest 带 reader 的,ContentLength=0 时自动用 chunked。
	req.ContentLength = -1

	resp, err := streamingClient.Do(req) // C1:共享连接池
	if err != nil {
		return fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	// P1-#8:严格检查 JSON 解码
	var result struct {
		TransferID string `json:"transfer_id"`
		Bytes      int64  `json:"bytes"`
		SHA256     string `json:"sha256"`
		Status     string `json:"status"`
		Error      string `json:"error"`
	}
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&result); err != nil {
		return fmt.Errorf("解析响应失败 (HTTP %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode >= 400 {
		msg := result.Error
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusForbidden {
			return errBlocked("上传被拒绝: " + msg) // B6:策略拦截专用退出码
		}
		return fmt.Errorf("上传失败: %s", msg)
	}

	// P0-#1:本地 hasher 此时已完成,与 Agent 回传的 sha256 比对
	localSHA := fmt.Sprintf("%x", hasher.Sum(nil))
	if !syncQuiet.Load() {
		textln()
		textf("✅ 上传完成: %s\n", formatSize(result.Bytes))
		textf("   Agent SHA256: %s\n", result.SHA256)
		if result.SHA256 == localSHA {
			textf("   ✅ 本地 SHA256 一致\n")
		}
	}
	if result.SHA256 != "" && localSHA != result.SHA256 {
		fmt.Fprintf(os.Stderr, "   ⚠️  校验不一致!本地=%s\n", localSHA)
		return errors.New("SHA256 校验失败,文件可能损坏")
	}
	lastXfer = xferOutcome{
		Direction: "upload", Mode: "relay", AgentID: agentID, RemotePath: remotePath, LocalPath: localPath,
		Bytes: result.Bytes, SHA256: result.SHA256, SHA256Verified: result.SHA256 != "" && result.SHA256 == localSHA,
	}
	return nil
}

// P0-#2:下载 ContentLength=-1 时降级显示已写字节数 + 速率
// P0-#3:URL 参数用 QueryEscape 编码
// A7:支持 - 作为 localPath,写 stdout(管道: reins file download -a x remote - | gzip > f.gz)
// O3:大文件(>50MB)自动走分片下载(并发 + 断点续传),经 nginx 不再依赖单连接超时
func fileDownload(cfg config, args []string) error {
	cfg, agentID, remotePath, localPath, err := fileArgs(cfg, args,
		"用法: reins file download -a <agent> [--concurrency N] [--chunk-size 10M] [--chunk-retry 3] <remote-path> <local-path|->")
	if err != nil {
		return err
	}
	if agentID == "" {
		return errors.New("-a <agent_id> 必填")
	}

	// O3:管道模式(stdout)不分片(无法切片写 stdout);非管道大文件走分片
	knownSize := int64(-1) // 探到的远端文件大小:整文件下载拿它对长度(没探到、管道模式是 -1)
	if localPath != "-" {
		// 先查远端文件大小(按 Agent 平台选方言)。查不到不等于文件不存在——相对路径靠目标机上的
		// workspace 探测,探不到时也算没查到——所以照旧走整文件下载,由 Agent 那头给出真实结果;
		// 这里只把「为什么没走分片」说出来(修前一声不响:Linux Agent 上大文件从来不分片)。
		if sz, err := remoteFileSize(cfg, agentID, remotePath); err == nil && sz > chunkThreshold {
			return fileDownloadChunked(cfg, agentID, remotePath, localPath, sz)
		} else if errors.Is(err, errRemoteNotFound) {
			fmt.Fprintf(os.Stderr, "⚠️  远端没查到 %s(相对路径按 Agent 的 workspace 探测,探不到时也算没查到),不分片、按整文件下载\n", remotePath)
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  查询远端文件大小失败(%v),不分片、按整文件下载\n", err)
		} else {
			knownSize = sz
		}
	}

	// 同一个本地文件,同一时刻只许一个下载在写:整文件(下面的直连路径和中继路径)写的是同一个 <目标>.dlpart。
	// 分片那条路在 fileDownloadChunked 里拿同一把锁;管道模式(-)没有本地文件,不拿。见 downloadlock.go。
	if localPath != "-" {
		release, lerr := acquireDownloadLock(localPath)
		if lerr != nil {
			return lerr
		}
		defer release()
	}

	// Phase1 直连优先:非管道模式先试直连,失败回落中继
	if !noDirectMode && !directDisabled.Load() && localPath != "-" {
		if err := tryDirectDownloadFile(cfg, agentID, remotePath, localPath); err == nil {
			return nil
		} else if isExitFinalRefusal(err) {
			return err // 策略拦截 / 文件不存在是终态:中继路径同样会被 Agent 拒,直接上报(上传方向一直如此)
		} else if !errors.Is(err, errDirectUnavailable) {
			fmt.Fprintf(os.Stderr, "⚠️  直连下载失败(%v),回落中继路径\n", err)
		}
	}

	transferID := "xfer-" + fmt.Sprint(uniqueNano())
	q := url.Values{}
	q.Set("agent_id", agentID)
	q.Set("path", remotePath)
	q.Set("transfer_id", transferID)
	u := cfg.relay + "/api/transfer/download?" + q.Encode()

	// 管道模式下 stdout 只有文件的内容:这一行走 stderr(修前走 stdout,数据流前面多一行文字——2026-12-25)
	if localPath == "-" {
		fmt.Fprintf(os.Stderr, "下载 %s:%s → stdout\n", agentID, remotePath)
	} else {
		textf("下载 %s:%s → %s\n", agentID, remotePath, localPath)
	}

	req, err := http.NewRequest("POST", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.token)

	resp, err := streamingClient.Do(req) // C1:共享连接池
	if err != nil {
		return fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		var errBody struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		errMsg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if errBody.Error != "" {
			errMsg = errBody.Error
		}
		if resp.StatusCode == http.StatusForbidden {
			return errBlocked("下载被拒绝: " + errMsg)
		}
		if resp.StatusCode == http.StatusNotFound {
			return errNotFound("下载失败: " + errMsg)
		}
		return fmt.Errorf("下载失败: %s", errMsg)
	}

	// 长度对账(2026-12-25):应答正常收尾了、字节却不够的事是有的——Agent 断线、被中间的代理掐断。
	// Relay 没传完不让应答正常收尾(同日),应答头里还带文件大小 X-Xfer-Size;老 Relay 没有这个头,退而用前面
	// 探到的大小;都没有(管道模式 + 老 Relay)就没法对。修前这条路只看「读的时候没报错」——半截文件落盘、
	// 打「下载完成」、退出码 0(分片下载逐片对长度、直连下载 2026-12-24 起对长度,只有这条路漏着)。
	wantSize := knownSize
	if v := resp.Header.Get("X-Xfer-Size"); v != "" {
		if n, perr := strconv.ParseInt(v, 10, 64); perr == nil && n >= 0 {
			wantSize = n
		}
	}

	// A7:管道模式或普通模式选 writer
	pipeMode := localPath == "-"
	if pipeMode {
		// 已经写出去的收不回来:长度不对时退出码说明没下完,别让下游把这半截当成整个文件
		written, err := io.Copy(os.Stdout, resp.Body)
		if err != nil {
			return fmt.Errorf("写入 stdout 失败: %w", err)
		}
		if wantSize >= 0 && written != wantSize {
			return fmt.Errorf("下载不完整: 收到 %s,应为 %s(已写出的部分留在 stdout 里)", formatSize(written), formatSize(wantSize))
		}
		fmt.Fprintf(os.Stderr, "✅ 下载完成: %s\n", formatSize(written))
		return nil // stdout 是文件内容:不记结局(cmdFile 不会再往 stdout 上接 JSON)
	}

	// 先写 <目标>.dlpart,下完了改名顶替目标文件:下不完的时候目标位置原来的文件不动
	// (修前一开始就 os.Create 目标文件——原来的好文件先被截了,下载再失败就什么也不剩)。
	// 与直连下载同一个临时名(两条路径不会同时写它)。
	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return fmt.Errorf("创建目录失败: %w", err)
	}
	partPath := localPath + ".dlpart"
	f, err := os.Create(partPath)
	if err != nil {
		return fmt.Errorf("创建文件失败: %w", err)
	}
	discard := func() { f.Close(); os.Remove(partPath) }
	pw := &progressWriter{w: f, total: resp.ContentLength, label: "下载"} // ContentLength 可能 -1(流式)
	written, err := io.Copy(pw, resp.Body)
	if err != nil {
		discard()
		return fmt.Errorf("写入文件失败: %w", err)
	}
	if wantSize >= 0 && written != wantSize {
		discard()
		return fmt.Errorf("下载不完整: 收到 %s,应为 %s", formatSize(written), formatSize(wantSize))
	}
	if err := f.Close(); err != nil {
		os.Remove(partPath)
		return fmt.Errorf("写入文件失败: %w", err)
	}
	if err := os.Rename(partPath, localPath); err != nil {
		os.Remove(partPath)
		return fmt.Errorf("落盘失败: %w", err)
	}
	if !syncQuiet.Load() {
		pw.finish()
		textln()
		// 成功提示打 stdout(与 upload 路径一致);写文件模式 stdout 无数据流,不会互相污染。
		// 使用会话实证(2026-08):成功信息打 stderr 会被 PS 5.1 $ErrorActionPreference='Stop' 误判为错误。
		textf("✅ 下载完成: %s\n", formatSize(written))
	}
	// 整文件下载两端都不算 SHA256(已入档的边界):结局里只有长度对过账
	lastXfer = xferOutcome{Direction: "download", Mode: "relay", AgentID: agentID, RemotePath: remotePath, LocalPath: localPath, Bytes: written}
	return nil
}

// === shell 子命令 ===

func cmdShell(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins shell open -a <agent> [--cols 80] [--rows 24] [--shell powershell]")
	}
	switch args[0] {
	case "open":
		return shellOpen(cfg, args[1:])
	default:
		return fmt.Errorf("未知 shell 子命令: %s (可用: open)", args[0])
	}
}

// shellOpen 打开交互式终端。
//
// 实现方式:通过 /api/shell/open 开会话 → 读本地 stdin 发 /api/shell/input →
// 订阅 SSE /api/events 接收 shell_output → Ctrl+C 或 exit 后调 /api/shell/close。
//
// 局限:Relay 当前 shell_output 经 EventBus 广播给所有订阅者,CLI 需按 sessionID 过滤。
// 这里采用轻量 SSE 订阅 + 按 session 过滤 + raw 模式读取本地输入。
func shellOpen(cfg config, args []string) error {
	fs := flag.NewFlagSet("shell open", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	agentID := fs.String("a", "", "目标 Agent ID(必填)")
	cols := fs.Int("cols", 80, "终端列数")
	rows := fs.Int("rows", 24, "终端行数")
	shellName := fs.String("shell", "powershell", "shell 类型: powershell/cmd/bash")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *agentID == "" {
		return errors.New("-a <agent_id> 必填")
	}

	// 1. 开会话
	var openResp struct {
		SessionID string `json:"session_id"`
		AgentID   string `json:"agent_id"`
	}
	body := map[string]any{
		"agent_id": *agentID,
		"cols":     *cols,
		"rows":     *rows,
		"shell":    *shellName,
	}
	if err := apiPost(cfg, "/api/shell/open", body, &openResp); err != nil {
		return err
	}
	sessionID := openResp.SessionID
	textf("已开启 shell 会话: %s (agent=%s shell=%s)\n", sessionID, *agentID, *shellName)
	textf("输入命令回车发送,输入 :q 或 Ctrl+C 退出\n\n")

	// 2. 启动 SSE 订阅 goroutine 接收输出
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go sseSubscribe(ctx, cfg, sessionID, *agentID)

	// 3. 读本地 stdin → 发 input
	defer func() {
		// 关闭会话
		closeBody := map[string]string{"session_id": sessionID, "agent_id": *agentID}
		_ = apiPost(cfg, "/api/shell/close", closeBody, nil)
		textln("\n已关闭 shell 会话")
	}()

	// 监听 Ctrl+C
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	// 主循环:读 stdin
	buf := make([]byte, 4096)
	for {
		// 简化:按行读取
		line, err := readLine()
		if err != nil {
			return nil
		}
		if line == ":q" || line == "exit" {
			return nil
		}
		select {
		case <-sigCh:
			return nil
		default:
		}
		// 发送命令 + 换行
		input := line + "\n"
		dataB64 := base64Encode([]byte(input))
		inputBody := map[string]string{
			"session_id": sessionID,
			"agent_id":   *agentID,
			"data_b64":   dataB64,
		}
		if err := apiPost(cfg, "/api/shell/input", inputBody, nil); err != nil {
			fmt.Fprintf(os.Stderr, "发送失败: %v\n", err)
		}
		_ = buf
	}
}

// sseSubscribe 订阅 SSE 事件流,过滤出当前 sessionID 的 shell_output。
func sseSubscribe(ctx context.Context, cfg config, sessionID, agentID string) {
	u := cfg.relay + "/api/events"
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return
	}
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := streamingClient.Do(req) // C1:共享连接池
	if err != nil {
		return
	}
	defer resp.Body.Close()

	// 简单 SSE 解析:按行读,event: / data: 配对
	scanner := newSSEScanner(resp.Body)
	for {
		ev, err := scanner.Next()
		if err != nil {
			return
		}
		if ev.event != "shell_output" {
			continue
		}
		var outer struct {
			AgentID string          `json:"agent_id"`
			Data    json.RawMessage `json:"data"`
		}
		if json.Unmarshal(ev.data, &outer) != nil {
			continue
		}
		if outer.AgentID != agentID {
			continue
		}
		var out proto.ShellOutput
		if json.Unmarshal(outer.Data, &out) != nil {
			continue
		}
		if out.SessionID != sessionID {
			continue
		}
		if out.DataB64 != "" {
			if decoded, err := base64Decode(out.DataB64); err == nil {
				os.Stdout.Write(decoded)
				os.Stdout.Sync()
			}
		}
		if out.Exit {
			textf("\n[进程退出 code=%d]\n", out.ExitCode)
			return
		}
	}
}

// apiPostRetry 对幂等请求做有限重试。
// C3:网络抖动不再直接失败,带退避重试 2 次。
// 仅用于已知幂等的请求(带 idempotency_key 的 task 提交、GET 请求)。
func apiPostRetry(cfg config, path string, body any, v any, maxRetry int) error {
	var lastErr error
	for attempt := 0; attempt <= maxRetry; attempt++ {
		err := apiPost(cfg, path, body, v)
		if err == nil {
			return nil
		}
		lastErr = err
		// 只对网络类错误重试(不是 4xx 业务错误)
		if !isRetryableErr(err) {
			return err
		}
		if attempt < maxRetry {
			backoff := time.Duration(1<<attempt) * 500 * time.Millisecond // 0.5s, 1s, 2s...
			fmt.Fprintf(os.Stderr, "请求失败(%v),%v 后重试 %d/%d...\n", err, backoff, attempt+1, maxRetry)
			time.Sleep(backoff)
		}
	}
	return lastErr
}

// isRetryableErr 判断错误是否值得重试(网络抖动、超时、连接重置)。
// P1 修复:优先用类型化判断(errors.As + net.Error),文本匹配作为兜底。
// 避免单纯依赖错误文案(Go 版本/库更新会失效)。
func isRetryableErr(err error) bool {
	// 1. 类型化判断:net.Error 的 Timeout()
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// 2. url.Error 包装的网络错误
	var urlErr *url.Error
	if errors.As(err, &urlErr) && (urlErr.Timeout() || urlErr.Temporary()) {
		return true
	}
	// 3. 兜底:错误消息匹配(覆盖库版本差异)
	msg := err.Error()
	for _, s := range []string{
		"EOF", "connection reset", "broken pipe",
		"no such host", "connection refused",
		"network is unreachable", "TLS handshake",
		"i/o timeout", "context deadline exceeded",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// apiGetRetry 对 GET 做有限重试(GET 天然幂等)。
func apiGetRetry(cfg config, path string, v any, maxRetry int) error {
	var lastErr error
	for attempt := 0; attempt <= maxRetry; attempt++ {
		err := apiGet(cfg, path, v)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryableErr(err) {
			return err
		}
		if attempt < maxRetry {
			backoff := time.Duration(1<<attempt) * 500 * time.Millisecond
			time.Sleep(backoff)
		}
	}
	return lastErr
}

// === HTTP 客户端辅助 ===

func apiGet(cfg config, path string, v any) error {
	u := cfg.relay + path
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return err
	}
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	resp, err := controlClient.Do(req)
	if err != nil {
		return fmt.Errorf("请求 %s 失败: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return apiStatusError(path, resp.StatusCode, readError(resp.Body))
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return fmt.Errorf("%s: 解析响应失败: %w", path, err)
	}
	return nil
}

func apiPost(cfg config, path string, body any, v any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("序列化请求体失败: %w", err)
	}
	u := cfg.relay + path
	req, err := http.NewRequest("POST", u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.token)
	}
	resp, err := controlClient.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s 失败: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return apiStatusError(path, resp.StatusCode, readError(resp.Body))
	}
	if v != nil {
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			return fmt.Errorf("%s: 解析响应失败: %w", path, err)
		}
	}
	return nil
}

// apiStatusError 把 Relay 的 4xx / 5xx 变成 error。403 是策略 / 权限拒绝(命令黑名单、电源操作的标签白名单、
// 角色与租户边界)——退出码 5「策略拦截」,与 help 里写的一致;修前一律 1,这个退出码只有文件传输被 Agent
// 拒绝时才会出现。文案不变。
func apiStatusError(path string, status int, msg string) error {
	if status == http.StatusForbidden {
		return errBlocked(path + ": " + msg)
	}
	return errors.New(path + ": " + msg)
}

// readError 读取错误响应体并尝试提取 error 字段。
func readError(r io.Reader) string {
	var errBody struct {
		Error string `json:"error"`
	}
	raw, _ := io.ReadAll(r)
	if json.Unmarshal(raw, &errBody) == nil && errBody.Error != "" {
		return errBody.Error
	}
	if len(raw) > 0 {
		return strings.TrimSpace(string(raw))
	}
	return "未知错误"
}

// === 工具函数 ===

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func formatSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for nn := n / unit; nn >= unit; nn /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// fileArgs 解析 file upload / download 的参数:目标 Agent、三个分片 flag、恰好两个位置参数。
// 修前是 extractArg + extractTwoPos:分片 flag 写错(--concurrency abc / --chunk-size -5)被静默忽略、
// 按默认值继续传;不认识的参数和多余的位置参数悄悄丢掉;写在子命令后面的 --relay / --token 不生效,
// 连的还是默认地址。
func fileArgs(cfg config, args []string, usage string) (config, string, string, string, error) {
	a, err := parseArgs(&cfg, args, "-a", "--concurrency", "--chunk-size", "--chunk-retry")
	if err != nil {
		return cfg, "", "", "", err
	}
	if err := applyChunkArgs(a); err != nil {
		return cfg, "", "", "", err
	}
	switch {
	case len(a.pos) == 2:
	case len(a.pos) > 2:
		return cfg, "", "", "", fmt.Errorf("%s\n(恰好两个位置参数,多余的是: %s)", usage, strings.Join(a.pos[2:], " "))
	default:
		return cfg, "", "", "", errors.New(usage + "\n(需要 <local-path> <remote-path> 两个位置参数;下载时是 <remote-path> <local-path>)")
	}
	return cfg, a.Get("-a"), a.pos[0], a.pos[1], nil
}

// applyChunkArgs 取三个分片 flag 的值(严格:写错了报错,不悄悄用默认值)。
// --chunk-size 上限 128MB,防 OOM(流式上传后内存占用小,但仍需限制单片大小)。
func applyChunkArgs(a cmdArgs) error {
	n, err := a.posCount("--concurrency", concurrencyArg, 1, 1024)
	if err != nil {
		return err
	}
	concurrencyArg = n
	if a.Has("--chunk-size") {
		v := strings.TrimSpace(a.Get("--chunk-size"))
		size, err := parseSize(v)
		if err != nil || size <= 0 {
			return fmt.Errorf("--chunk-size 应为大于 0 的大小(可带 K / M / G),实际 %q", v)
		}
		if size > 128*1024*1024 {
			return fmt.Errorf("--chunk-size 超过上限 128M: %s", v)
		}
		chunkSizeArg = size
	}
	n, err = a.posCount("--chunk-retry", chunkMaxRetryArg, 1, 1000)
	if err != nil {
		return err
	}
	chunkMaxRetryArg = n
	return nil
}

// parseSize 解析带单位的大小字符串("10M"/"1G"/"5242880"),返回字节数。
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("空")
	}
	mult := int64(1)
	switch s[len(s)-1] {
	case 'k', 'K':
		mult, s = 1024, s[:len(s)-1]
	case 'm', 'M':
		mult, s = 1024*1024, s[:len(s)-1]
	case 'g', 'G':
		mult, s = 1024*1024*1024, s[:len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	return n * mult, nil
}

// === 进度跟踪(上传/下载共用,P0-#2 修复 ContentLength=-1 降级)===

type progressReader struct {
	r        io.Reader
	total    int64
	label    string
	read     int64
	lastTime time.Time
	lastRate int64
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	pr.read += int64(n)
	pr.maybePrint()
	return n, err
}

func (pr *progressReader) maybePrint() {
	if syncQuiet.Load() {
		return // sync 并行模式:逐文件进度必交错,静默
	}
	now := time.Now()
	if now.Sub(pr.lastTime) < 200*time.Millisecond && pr.total > 0 && pr.read < pr.total {
		return // 百分比模式 200ms 限流
	}
	pr.lastTime = now
	if pr.total > 0 {
		pct := pr.read * 100 / pr.total
		textf("\r%s: %d%% (%s / %s)   ", pr.label, pct, formatSize(pr.read), formatSize(pr.total))
	} else {
		// 降级:仅显示已读字节 + 估算速率
		textf("\r%s: %s   ", pr.label, formatSize(pr.read))
	}
}

type progressWriter struct {
	w        io.Writer
	total    int64
	label    string
	written  int64
	start    time.Time
	lastTime time.Time
}

func (pw *progressWriter) Write(p []byte) (int, error) {
	n, err := pw.w.Write(p)
	pw.written += int64(n)
	if pw.start.IsZero() {
		pw.start = time.Now()
	}
	pw.maybePrint()
	return n, err
}

func (pw *progressWriter) maybePrint() {
	if syncQuiet.Load() {
		return // sync 并行模式:逐文件进度必交错,静默
	}
	now := time.Now()
	if now.Sub(pw.lastTime) < 200*time.Millisecond && pw.total > 0 && pw.written < pw.total {
		return
	}
	pw.lastTime = now
	if pw.total > 0 {
		pct := pw.written * 100 / pw.total
		textf("\r%s: %d%% (%s / %s)   ", pw.label, pct, formatSize(pw.written), formatSize(pw.total))
	} else {
		// P0-#2:ContentLength=-1 降级显示 已写字节数 + 速率
		elapsed := now.Sub(pw.start)
		rate := int64(0)
		if elapsed > 0 {
			rate = int64(float64(pw.written) / elapsed.Seconds())
		}
		textf("\r%s: %s (%s/s)   ", pw.label, formatSize(pw.written), formatSize(rate))
	}
}

// finish 在所有数据写完后强制刷新一次最终状态(与 maybePrint 一样尊重 syncQuiet)。
func (pw *progressWriter) finish() {
	if syncQuiet.Load() {
		return
	}
	if pw.total > 0 {
		textf("\r%s: 100%% (%s / %s)   ", pw.label, formatSize(pw.written), formatSize(pw.total))
	} else {
		elapsed := time.Since(pw.start)
		rate := int64(0)
		if elapsed > 0 {
			rate = int64(float64(pw.written) / elapsed.Seconds())
		}
		textf("\r%s: %s (%s/s)   ", pw.label, formatSize(pw.written), formatSize(rate))
	}
}

// === SSE scanner + base64 辅助 ===

type sseEvent struct {
	event string
	data  []byte
}

type sseScanner struct {
	r            *bufioReader
	cur          sseEvent
	pendingEvent string
}

func newSSEScanner(r io.Reader) *sseScanner {
	return &sseScanner{r: newBufioReader(r)}
}

// Next 返回下一个完整 SSE 事件(event/data 配对,空行分隔)。
func (s *sseScanner) Next() (*sseEvent, error) {
	var event string
	var dataBuf bytes.Buffer
	for {
		line, err := s.r.ReadString('\n')
		if err != nil && line == "" {
			if event != "" || dataBuf.Len() > 0 {
				s.cur = sseEvent{event: event, data: dataBuf.Bytes()}
				return &s.cur, nil
			}
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			// 空行 = 事件边界
			if event != "" || dataBuf.Len() > 0 {
				s.cur = sseEvent{event: event, data: dataBuf.Bytes()}
				return &s.cur, nil
			}
			continue
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") {
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
		if err != nil {
			break
		}
	}
	if event != "" || dataBuf.Len() > 0 {
		s.cur = sseEvent{event: event, data: dataBuf.Bytes()}
		return &s.cur, nil
	}
	return nil, io.EOF
}

// readLine 从共享 stdin 读一行(去除换行符)。
// C4 修复:必须用 sharedStdinReader 复用 bufio buffer,否则管道输入丢数据。
func readLine() (string, error) {
	r := sharedStdinReader()
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func printUsage() {
	textp(`reins ` + version + ` —— 企业级零信任远程访问平台 CLI

用法:
  reins [全局 flags] <command> [args]

全局 flags:
  --relay <URL>    Relay 地址(默认 http://127.0.0.1:7780,环境变量 REINS_RELAY)
  --token <TOKEN>  鉴权 token(环境变量 REINS_TOKEN)
  -o json          JSON 输出模式(脚本可解析)
  --insecure       跳过 TLS 校验(自签证书;环境变量 REINS_INSECURE)
  --cacert <path>  自定义 CA 证书(环境变量 REINS_CACERT)

环境变量(一次 export 终身有效,免每条命令敲 --relay/--token 前缀):
  REINS_RELAY / REINS_TOKEN / REINS_INSECURE / REINS_CACERT / REINS_OUTPUT / REINS_NO_DIRECT
  例: export REINS_RELAY=https://relay:7780 REINS_TOKEN=xxx REINS_INSECURE=1

退出码: 0=成功 | 1=错误 | 2=任务失败 | 3=超时 | 4=未找到 | 5=策略拦截

 ══════════════════════════════════════════════
 诊断 (Diagnostics)
══════════════════════════════════════════════
  status                         Relay 状态(healthz+metrics+agents)
  bootstrap [--host IP]          生成一行远程部署命令(复制到目标机执行)
  sysinfo -a <agent>             远端系统体检(CPU/内存/磁盘/网络)
  topology                       多 Agent 拓扑视图(按 tag 分组)
  diagnose --tag <tag>           批量诊断(并行体检+告警汇总)
  compare <a1> <a2>              差异分析(OS/内存/服务对比)
  net ping/dns/trace/ports/check 远端网络诊断

══════════════════════════════════════════════
 执行 (Execution)
══════════════════════════════════════════════
  task run -a <agent> -c <cmd>   下发命令并等待结果
  task stream -a <agent> -c <cmd> 流式执行(SSE 实时 stdout)
  exec -a <a1,a2> -c <cmd>       多 Agent 并行执行
  exec --tag <k=v> -c <cmd>      按标签选目标(批量部署:对每个 Agent 各跑一次 deploy run)
  workflow run <wf.json>         多步编排(条件+变量提取+on_failure)
  shell open -a <agent>          交互式终端(录屏归档)
  rules read -a <agent> [-p dir] 加载被部署项目的 .reins/rules.md 规则
                                 (AI/自动化操作前必须先读;ack 自动缓存)

══════════════════════════════════════════════
 传输 (Transfer)
══════════════════════════════════════════════
  file upload -a <agent> <l> <r> 上传文件(SHA256 双边校验)
  file download -a <agent> <r> <l> 下载文件
  sync push -a <agent> <dir> <r> 目录级同步(本地→远端)
  sync pull -a <agent> <r> <dir> 目录级同步(远端→本地)

══════════════════════════════════════════════
 部署 (Deploy)
══════════════════════════════════════════════
  deploy run <playbook.json>     多步编排(upload→exec→verify)
  deploy validate <playbook>     校验 playbook
  tunnel -L <port>:<h>:<p> -a <a> 端口转发(SSH -L 体验)
  update upload -f <agent.exe>  上传更新包到 Relay 版本仓库
  update list                    列出版本仓库里的版本
  update push -a <agent> --version <v>  Agent 自更新(rename+copy+重启)
                                 (-f <文件> 直接推本地文件;rollback 尚未实现)

══════════════════════════════════════════════
 主从救援 (Master-Slave Rescue)
══════════════════════════════════════════════
  rescue status -a <master>      查主监控的从的状态
  rescue restart -a <master>     经主重启从服务
  rescue rollback -a <master>    经主 .bak 回滚从
  rescue update -a <slave> -v V  经 Relay 推版本救援从

══════════════════════════════════════════════
 配置与搜索 (Config & Search)
══════════════════════════════════════════════
  config get -a <agent> <file>   读取远端配置
  config set -a <agent> <f> <k=v> 修改配置(自动备份)
  find name -a <agent> <pattern> 按文件名查找
  find grep -a <agent> <pattern> 文件内容搜索
  logs tail -a <agent> <file>    实时 tail 远端日志
  logs read/list/search -a <a>   读 / 列 / 搜远端日志

══════════════════════════════════════════════
 监控 (Monitoring)
══════════════════════════════════════════════
  monitor top -a <agent>         全维度资源监控(glances TUI)
  monitor cpu/disk/net/gpu       单维度监控
  snapshot take -a <agent>       系统状态快照(存到本地)
  snapshot list/diff             已保存快照的列表与差异
  events                        实时事件流(agent上线/任务结果/策略拦截)
  task stream -a <agent> -c <cmd> 流式任务(SSE 实时 stdout,非轮询)
  health-check [--tag] [--schedule] 健康巡检(一次性/定时 cron)
  alert add --agent <id> --metric cpu --gt 90  告警规则(CPU/内存/磁盘阈值)
  alert list                     列出告警规则
  inventory [--format csv|json]  Agent 清单导出
  history [-n 100]              历史趋势统计(成功率+分布)

══════════════════════════════════════════════
 管理 (Management)
══════════════════════════════════════════════
  agent list [tag]               列出 Agent(tag 过滤)
  agent revoke/enroll-token      Agent 证书管理
  service list/start/stop -a <a> 服务管理(Windows / systemd)
  proc list/kill -a <agent>      进程管理
  power shutdown/restart -a <a>  电源操作(需标签授权)
  watch add -a <agent> --svc <n> 进程守护(不在运行就拉起)
  cron list/add/delete           定时任务

══════════════════════════════════════════════
 工具 (Tools)
══════════════════════════════════════════════
  events                        实时事件流(agent上线/任务结果/策略拦截)
  completion <bash|zsh|pwsh|fish> 生成 shell 补全
  version                        版本信息

示例:
  reins status
  reins task run -a win-pc -c "Get-Date"
  reins exec --tag env=prod -c "Get-Service MyApp"
  reins monitor top -a win-pc
  reins tunnel -L 3306:db:3306 -a agent-01
  reins deploy run deploy.json
  reins snapshot take -a win-pc --output json > baseline.json
`)
}
