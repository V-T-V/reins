package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	svc "github.com/kardianos/service"

	"github.com/V-T-V/reins/executors"
)

// program 实现 svc.Interface，由 kardianos 在服务模式下驱动。
type program struct {
	cfg  Config
	disp *executors.Dispatcher

	ctx    context.Context
	cancel context.CancelFunc
}

// serviceNew 按服务描述造一个 svc.Service(默认是 kardianos 的 New;用例里换成只记录名字的假货)。
var serviceNew = svc.New

func (p *program) Start(s svc.Service) error {
	// 在独立 goroutine 中跑，避免阻塞 SCM 的启动调用
	p.ctx, p.cancel = context.WithCancel(context.Background())
	go p.run()
	return nil
}

func (p *program) Stop(s svc.Service) error {
	if p.cancel != nil {
		p.cancel()
	}
	return nil
}

func (p *program) run() {
	// 自更新健康自检(若有 .update-pending 标记,启动 60s 倒计时)
	StartHealthCheck()
	// M1 主从架构:master 角色启动本地看门狗
	StartWatchdog(p.cfg)
	a := NewAgent(p.cfg, p.disp)
	// G1 修复:服务模式也接线 mTLS(与 runForeground 一致)。
	// 连不上的那一类失败在里面按退避重试,拿到证书才往下走;这里拿到的错误只有两种:
	// 服务被停止(ctx 取消),或 Relay 明确拒绝(令牌无效、没开 mTLS)。
	if err := setupAgentCertsWithRetry(p.ctx, a, p.cfg); err != nil {
		if p.ctx.Err() != nil {
			return // 停止服务
		}
		// Relay 明确拒绝:和以前一样记一条日志继续——Relay 没开 mTLS 时,带着 token 照样连得上
		log.Printf("[service] mTLS 证书初始化失败: %v", err)
	}
	if err := a.Run(p.ctx); err != nil && p.ctx.Err() == nil {
		log.Printf("[service] Agent 异常退出: %v", err)
	}
	// U1:自更新成功后显式退出,触发 SCM OnFailure=restart 激活新版本
	// (原实现只 return,run 是 goroutine,主进程不退出→新二进制永不生效)
	if pendingRestart {
		log.Printf("[service] 自更新完成,退出进程以激活新版本(SCM 将重启)...")
		os.Exit(0)
	}
}

// serviceConfig 构造 kardianos 服务描述。
//
// 自更新关键:Option["OnFailure"]="restart" 让服务意外停止时 SCM 自动重启。
// Agent 自更新流程是"rename+copy 后主动退出",依赖 SCM 把新版本拉起来。
//
// M1 主从架构:服务名按 Role 推导(master/slave/兼容),避免主从注册冲突。
func serviceConfig(cfg Config) *svc.Config {
	name := cfg.DerivedServiceName()
	displayName := "reins Remote Agent"
	switch cfg.Role {
	case "master":
		displayName = "reins Master Agent (稳定,管从)"
	case "slave":
		displayName = "reins Slave Agent (业务,可更新)"
	}
	return &svc.Config{
		Name:        name,
		DisplayName: displayName,
		Description: "reins 远程自动化执行 Agent——经反向 WebSocket 连接中继服务器,执行下发的自动化任务。",
		// Arguments:服务启动时调用的参数。kardianos 会自动加上可执行文件路径。
		// 这里不带子命令(空参 = run 模式),从配置文件读 Relay 地址。
		Arguments: []string{},
		Option: map[string]interface{}{
			// 自更新依赖:服务意外停止时自动重启(延迟 3 秒,给文件操作留时间)
			"OnFailure":              "restart",
			"OnFailureDelayDuration": "3s",
			"OnFailureResetDuration": "300s", // 5 分钟内连续失败才计数
		},
	}
}

// runServiceMode 服务模式：由 SCM 调起，无子命令，从配置文件加载。
func runServiceMode(cfg Config, disp *executors.Dispatcher) error {
	prog := &program{cfg: cfg, disp: disp}
	s, err := serviceNew(prog, serviceConfig(cfg))
	if err != nil {
		return err
	}
	// 捕获信号也优雅停止
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-sigCtx.Done()
		_ = s.Stop()
	}()

	log.Printf("[agent] 服务模式启动 (pid=%d)", os.Getpid())
	return s.Run()
}

// installService 注册并可选立即启动。
func installService(cfg Config) error {
	s, err := serviceNew(&program{cfg: cfg}, serviceConfig(cfg))
	if err != nil {
		return err
	}
	if err := s.Install(); err != nil {
		return err
	}
	log.Printf("[agent] 服务已安装。启动前请确认 %s 配置正确（relay_url 等）", configPath())
	if err := s.Start(); err != nil {
		log.Printf("[agent] 自动启动失败（服务已安装）: %v", err)
	} else {
		log.Printf("[agent] 服务已启动")
	}
	return nil
}

// uninstallService 卸载服务。cfg 只用来推出服务名(按 -role 装的服务叫 reins-slave / reins-master)。
func uninstallService(cfg Config) error {
	s, err := serviceNew(&program{cfg: cfg}, serviceConfig(cfg))
	if err != nil {
		return err
	}
	_ = s.Stop() // 尝试停止
	return s.Uninstall()
}

func startService(cfg Config) error {
	s, err := serviceNew(&program{cfg: cfg}, serviceConfig(cfg))
	if err != nil {
		return err
	}
	return s.Start()
}

func stopService(cfg Config) error {
	s, err := serviceNew(&program{cfg: cfg}, serviceConfig(cfg))
	if err != nil {
		return err
	}
	return s.Stop()
}

func serviceStatus(cfg Config) {
	s, err := serviceNew(&program{cfg: cfg}, serviceConfig(cfg))
	if err != nil {
		log.Printf("[agent] %v", err)
		return
	}
	st, err := s.Status()
	if err != nil {
		log.Printf("[agent] 状态查询失败: %v", err)
		return
	}
	var desc string
	switch st {
	case svc.StatusUnknown:
		desc = "未知"
	case svc.StatusRunning:
		desc = "运行中"
	case svc.StatusStopped:
		desc = "已停止"
	}
	// 同时输出到 stdout(供脚本捕获)和日志(供排错)。
	// 脚本靠 stdout 判断状态,日志保留运行轨迹。
	fmt.Printf("Running=%t Status=%s\n", st == svc.StatusRunning, desc)
	log.Printf("[agent] 服务状态: %s", desc)
}

// 跨平台辅助（connection.go 用）。在非 Windows 平台退化为合理默认。
func hostname() string {
	h, _ := os.Hostname()
	return h
}
func runtimeGOOS() string   { return runtime.GOOS }
func runtimeGOARCH() string { return runtime.GOARCH }
