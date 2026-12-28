package main

// Package main — 主 Agent 看门狗(M1 主从架构)。
//
// 本地看门狗 goroutine:主 Agent 每 30 秒检查从 Agent 的服务状态,
// 从挂了就在本地拉起(不依赖 Relay)。这是"主救援从"的兜底通道,
// 即使 Relay 宕机、网络中断,主仍能本地救援从。
//
// 救援策略(三级):
//  1. 轻度(服务停了):sc.exe start 拉起
//  2. 中度(连续 3 次启动失败):.bak 回滚(rename .bak→exe 再 start)
//  3. 重度(回滚也失败):记 slave-state.json,等 Relay 恢复后告警
//
// 不依赖 Relay,纯本地 sc.exe + 文件操作。
// 查不到从服务的状态(服务名对不上、sc.exe 起不来、SCM 没应答)时什么都不做——查不到不等于停了,
// 这时回滚会把一个好好的从 Agent 换成上一版(2026-12-24)。

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// watchdogInterval 看门狗检查周期。
// 30s 平衡响应速度与系统开销。
const watchdogInterval = 30 * time.Second

// maxStartRetries 连续启动失败多少次后触发 .bak 回滚。
const maxStartRetries = 3

// slaveStatePath 从状态记录文件路径(master 的 data 目录下)。
// 供 Relay/CLI 查询救援历史。变量只为测试能改。
var slaveStatePath = func() string {
	return filepath.Join(agentDataDir(), "slave-state.json")
}

// 看门狗与外界打交道的口子:都是变量,测试换成假的——测试机上不真的调 sc.exe、不改服务。
var (
	querySlaveStatus = queryServiceStatus // 查从服务的状态
	scStart          = defaultScStart     // sc.exe start
	scStop           = defaultScStop      // sc.exe stop
	renameFile       = os.Rename          // 回滚时换文件名
	rollbackStopWait = 2 * time.Second    // 回滚前等服务停下
)

func defaultScStart(svc string) (string, error) { return runSc("start", svc) }

func defaultScStop(svc string) error {
	_, err := runSc("stop", svc)
	return err
}

// runSc 跑 sc.exe,带回去掉首尾空白的输出。
func runSc(args ...string) (string, error) {
	out, err := exec.Command("sc.exe", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// slaveState 从的状态快照(每次检查后更新)。
type slaveState struct {
	SlaveAgentID  string    `json:"slave_agent_id"`
	SlaveService  string    `json:"slave_service"`
	LastStatus    string    `json:"last_status"` // running / stopped / unknown / rolled_back
	LastCheck     time.Time `json:"last_check"`
	RescueCount   int       `json:"rescue_count"`    // 累计救援次数
	LastRescue    time.Time `json:"last_rescue"`     // 最近一次救援时间
	LastRescueMsg string    `json:"last_rescue_msg"` // 最近一次救援描述
	RollbackCount int       `json:"rollback_count"`  // .bak 回滚次数
}

// StartWatchdog 启动看门狗 goroutine(仅 master 角色调用)。
//
// 非 master 角色或 SlaveExeDir 未配置时直接返回(无操作)。
// goroutine 生命周期与 Agent 主进程绑定(不响应 ctx,简化实现)。
func StartWatchdog(cfg Config) {
	if cfg.Role != "master" {
		return
	}
	if cfg.SlaveExeDir == "" {
		log.Printf("[watchdog] 未配置 slave_exe_dir,看门狗禁用")
		return
	}
	if runtime.GOOS != "windows" {
		log.Printf("[watchdog] 非 Windows 平台,看门狗禁用(当前 %s)", runtime.GOOS)
		return
	}
	slaveSvc := cfg.DerivedSlaveServiceName()
	log.Printf("[watchdog] 启动:监控从服务 %s (exeDir=%s)", slaveSvc, cfg.SlaveExeDir)
	go watchdogLoop(cfg, slaveSvc)
}

// DerivedSlaveServiceName 推导从的服务名。
// slave 的服务名通常是 reins-slave,但允许从 config 推导。
func (c Config) DerivedSlaveServiceName() string {
	// 从的服务名:如果 slave 显式配了 ServiceName 用它,否则按 slave role 推导
	// 注意:这里我们无法读到 slave 的 config,用约定:reins-slave
	// (主从配对时 install.ps1 会保证命名一致)
	return "reins-slave"
}

// watchdogState 看门狗跨周期的记忆。
type watchdogState struct {
	consecutiveFailures int
	firstCheck          bool
	lastStatus          string // 上一轮查到的状态(「查不到」出现了才记一次日志)
}

// watchdogLoop 看门狗主循环。
func watchdogLoop(cfg Config, slaveSvc string) {
	// 启动后先等一个周期,给从服务启动时间
	st := &watchdogState{firstCheck: true}
	for {
		time.Sleep(watchdogInterval)
		watchdogOnce(cfg, slaveSvc, st)
	}
}

// watchdogOnce 一个周期的检查与处置。
func watchdogOnce(cfg Config, slaveSvc string, st *watchdogState) {
	status := querySlaveStatus(slaveSvc)

	if status == "unknown" {
		// 查不到就是不知道:服务名对不上、sc.exe 起不来、SCM 没应答……这时不能断定从停了,更不能动它的文件——
		// 以前「查不到」和「停了」走同一条路:每轮 sc start,三轮之后把好好的从 Agent 的二进制换成上一版。
		if st.lastStatus != "unknown" {
			log.Printf("[watchdog] 查不到从服务 %s 的状态(服务名对不上 / SCM 没应答?):不救援、不回滚,下个周期再查", slaveSvc)
		}
		st.lastStatus = "unknown"
		st.consecutiveFailures = 0
		writeSlaveState(cfg, slaveSvc, "unknown", "", false)
		st.firstCheck = false
		return
	}

	if status == "running" {
		if !st.firstCheck && st.consecutiveFailures > 0 {
			log.Printf("[watchdog] 从服务 %s 已恢复运行(之前连续失败 %d 次)", slaveSvc, st.consecutiveFailures)
		}
		st.consecutiveFailures = 0
		st.lastStatus = "running"
		writeSlaveState(cfg, slaveSvc, "running", "", false)
		st.firstCheck = false
		return
	}

	// 从未运行 → 救援
	st.firstCheck = false
	st.lastStatus = status
	st.consecutiveFailures++
	log.Printf("[watchdog] 从服务 %s 状态=%s,启动失败累计 %d/%d,触发救援",
		slaveSvc, status, st.consecutiveFailures, maxStartRetries)

	msg := rescueSlave(cfg, slaveSvc, st.consecutiveFailures)
	writeSlaveState(cfg, slaveSvc, status, msg, false)

	// 连续失败超阈值 → 尝试 .bak 回滚
	if st.consecutiveFailures >= maxStartRetries {
		log.Printf("[watchdog] 连续 %d 次救援失败,尝试 .bak 回滚", st.consecutiveFailures)
		if rollbackSlave(cfg) {
			log.Printf("[watchdog] .bak 回滚成功,重置失败计数")
			st.consecutiveFailures = 0
			writeSlaveState(cfg, slaveSvc, "rolled_back", "", true)
		} else {
			log.Printf("[watchdog] .bak 回滚失败,等待下个周期重试")
		}
	}
}

// rescueSlave 执行一次救援:尝试 sc.exe start。
// 返回救援描述(用于 state 记录)。
func rescueSlave(cfg Config, slaveSvc string, attempt int) string {
	// 1. 尝试启动服务
	outStr, err := scStart(slaveSvc)
	if err == nil {
		log.Printf("[watchdog] sc start %s 成功: %s", slaveSvc, outStr)
		return fmt.Sprintf("sc start 成功(第 %d 次): %s", attempt, outStr)
	}
	// 启动失败可能是服务已禁用/二进制损坏/依赖缺失
	log.Printf("[watchdog] sc start %s 失败(第 %d 次): %v, out=%s", slaveSvc, attempt, err, outStr)
	return fmt.Sprintf("sc start 失败(第 %d 次): %s", attempt, outStr)
}

// rollbackSlave 从的 .bak 回滚:rename 当前 exe→.bad, rename .bak→exe。
// 回滚后由 SCM 的 OnFailure=restart 自动拉起旧版本。
//
// 路径约定:
//   - 从 exe: <SlaveExeDir>/reins-slave.exe
//   - 备份:   <SlaveExeDir>/reins-slave.exe.bak
//   - 损坏:   <SlaveExeDir>/reins-slave.exe.bad
func rollbackSlave(cfg Config) bool {
	slaveExe := filepath.Join(cfg.SlaveExeDir, "reins-slave.exe")
	bakPath := slaveExe + ".bak"
	badPath := slaveExe + ".bad"

	// 1. 检查 .bak 是否存在
	if _, err := os.Stat(bakPath); err != nil {
		log.Printf("[watchdog] .bak 不存在,无法回滚: %s", bakPath)
		return false
	}

	// 2. 先停服务(避免文件锁)
	scStop(cfg.DerivedSlaveServiceName())
	time.Sleep(rollbackStopWait)

	// 3. rename 坏 exe → .bad(保留以供分析)
	_ = os.Remove(badPath) // 清理旧 .bad
	movedAway := false
	if err := renameFile(slaveExe, badPath); err != nil {
		log.Printf("[watchdog] rename 坏 exe→.bad 失败: %v", err)
		// 坏 exe 可能被锁,继续尝试 .bak 覆盖(Windows 允许 rename 运行中的 exe,但被锁的会失败)
	} else {
		movedAway = true
	}

	// 4. rename .bak → exe
	if err := renameFile(bakPath, slaveExe); err != nil {
		log.Printf("[watchdog] rename .bak→exe 失败: %v", err)
		// 上一步已经把现役二进制挪成 .bad 了:正位上现在没有 exe,必须还回去——不然从服务连二进制都没有
		if movedAway {
			_ = putBackInPlace("watchdog", badPath, slaveExe)
		}
		return false
	}
	log.Printf("[watchdog] .bak 回滚完成: %s → %s", bakPath, slaveExe)

	// 5. 启动回滚后的服务
	if outStr, err := scStart(cfg.DerivedSlaveServiceName()); err != nil {
		log.Printf("[watchdog] 回滚后 sc start 失败(等 SCM 自动拉起): %v, out=%s", err, outStr)
	}
	return true
}

// putBackInPlace 回滚没换成功时,把刚挪成 .bad / .old-running 的二进制放回正位:先改名,改不回去就按字节拷回去。
// 正位上必须始终有一个 exe——两样都失败时大声报出来(要人工处理),并返回错误。
func putBackInPlace(tag, from, exe string) error {
	renameErr := renameFile(from, exe)
	if renameErr == nil {
		log.Printf("[%s] 已把原来的二进制放回正位: %s", tag, exe)
		return nil
	}
	if copyErr := copyBinaryStream(from, exe); copyErr != nil {
		log.Printf("[%s] ⚠️ 原来的二进制放不回正位(%s → %s): %v / %v,exe 现在不在正位上,需要人工处理", tag, from, exe, renameErr, copyErr)
		return fmt.Errorf("改名: %v;拷贝: %v", renameErr, copyErr)
	}
	log.Printf("[%s] rename 被拒,已按字节把原来的二进制拷回正位: %s", tag, exe)
	return nil
}

// queryServiceStatus 用 sc.exe query 查询服务状态。
// 返回 "running" / "stopped" / "unknown"。
func queryServiceStatus(svcName string) string {
	out, err := runSc("query", svcName)
	if err != nil {
		return "unknown" // 服务不存在或查询失败
	}
	return parseServiceState(out)
}

// parseServiceState 从 sc.exe query 的输出里读服务状态:
// "STATE : 4 RUNNING" → running;"STOPPED" / "STOP_PENDING" → stopped;其余 → unknown。
func parseServiceState(out string) string {
	// 解析 "STATE: 4 RUNNING" 或 "STATE: 1 STOPPED"
	outStr := strings.ToUpper(out)
	if strings.Contains(outStr, "RUNNING") {
		return "running"
	}
	if strings.Contains(outStr, "STOPPED") || strings.Contains(outStr, "STOP_PENDING") {
		return "stopped"
	}
	if strings.Contains(outStr, "START_PENDING") {
		return "running" // 正在启动,视为 running
	}
	return "unknown"
}

// writeSlaveState 记录从的状态到 slave-state.json。
// 供 Relay/CLI 查询救援历史(失败不影响主流程,仅记录)。
// 次数累加:救援一次 RescueCount +1、回滚一次 RollbackCount +1;从服务恢复运行只更新状态,历史不清零
// (以前每次都从零写,救援过后次数永远是 1、回滚次数永远是 0,恢复运行时连最近一次救援的记录也冲掉)。
func writeSlaveState(cfg Config, slaveSvc, status, rescueMsg string, rolledBack bool) {
	state := slaveState{
		SlaveAgentID: cfg.SlaveAgentID,
		SlaveService: slaveSvc,
		LastStatus:   status,
		LastCheck:    time.Now(),
	}
	if old, err := readSlaveState(); err == nil {
		state.RescueCount = old.RescueCount
		state.RollbackCount = old.RollbackCount
		state.LastRescue = old.LastRescue
		state.LastRescueMsg = old.LastRescueMsg
	}
	if rescueMsg != "" {
		state.LastRescue = time.Now()
		state.LastRescueMsg = rescueMsg
		state.RescueCount++
	}
	if rolledBack {
		state.RollbackCount++
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(agentDataDir(), 0755)
	_ = os.WriteFile(slaveStatePath(), data, 0644) // 非敏感,0644 即可
}

// readSlaveState 读取从状态(供 CLI/Relay 查询)。
func readSlaveState() (*slaveState, error) {
	data, err := os.ReadFile(slaveStatePath())
	if err != nil {
		return nil, err
	}
	var s slaveState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}
