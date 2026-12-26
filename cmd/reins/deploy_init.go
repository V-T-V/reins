// deploy init —— playbook 模板生成器。
//
// 模板来自真实使用会话验证过的部署模式(2026-08-31 loan-kiosk-platform
// 连续 5 轮部署沉淀):worktree 构建 → zip 上传(SHA256 双边校验)→ 解压 →
// robocopy /MIR 镜像(排除运行时目录/.env)→ npm install(npmmirror)→
// 重启计划任务 → 健康检查重试。手工重复 5 轮的模式固化为一条命令。
//
// 用法:
//
//	reins deploy init myapp                        # 基础模板(upload→exec→verify)
//	reins deploy init myapp --template zip-node    # zip 包+镜像同步+服务重启+健康检查
//	reins deploy init myapp -o dir/out.json --force
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// deployInit 生成 playbook 模板文件。flag 写在名称前后都行;不认识的参数、多余的位置参数都报错
// (修前用标准库 flag 包 + 手写的重排:名称后面多出来的位置参数被悄悄丢掉)。
func deployInit(args []string) error {
	a, err := parseArgsSpec(nil, args, argSpec{value: []string{"--template", "-template", "-o", "--o"}, bool: []string{"--force"}})
	if err != nil {
		return err
	}
	if len(a.pos) != 1 {
		return fmt.Errorf("用法: reins deploy init <名称> [--template basic|zip-node] [-o 输出路径] [--force](恰好一个位置参数,多余的是: %s)", strings.Join(a.pos, " "))
	}
	template := a.Get("--template", "-template")
	if template == "" {
		template = "basic"
	}
	out := a.Get("-o", "--o")
	force := a.Has("--force")
	name := a.pos[0]

	var pb *PlayBook
	switch template {
	case "basic":
		pb = basicPlaybook(name)
	case "zip-node":
		pb = zipNodePlaybook(name)
	default:
		return fmt.Errorf("未知模板: %s (可用: basic zip-node)", template)
	}

	path := out
	if path == "" {
		path = name + ".playbook.json"
	}
	if _, err := os.Stat(path); err == nil && !force {
		return fmt.Errorf("文件已存在: %s (覆盖请加 --force)", path)
	}
	data, err := json.MarshalIndent(pb, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0644); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(map[string]any{"path": path, "template": template, "steps": len(pb.Steps), "playbook": pb})
		return nil
	}
	textf("✅ 已生成 %s (模板 %s,%d 步)\n", path, template, len(pb.Steps))
	textf("   下一步: 修改 target/workspace/vars 后 reins deploy validate %s\n", path)
	return nil
}

// basicPlaybook 基础模板:上传二进制 → 停旧 → 启新 → 健康检查。
func basicPlaybook(name string) *PlayBook {
	return &PlayBook{
		Name:      name,
		Target:    "agent-YOUR-AGENT-ID",
		Workspace: `C:\apps\myapp`,
		Vars:      map[string]string{"port": "8080"},
		Steps: []PlayStep{
			{Name: "上传产物", Action: "upload", Src: "./app.exe", Dst: "app.exe.new"},
			{Name: "停服务", Action: "exec", Cmd: "Stop-Service myapp -ErrorAction SilentlyContinue", Timeout: 30},
			{Name: "替换", Action: "exec", Cmd: "Move-Item app.exe.new app.exe -Force"},
			{Name: "启服务", Action: "exec", Cmd: "Start-Service myapp", Timeout: 30},
			{Name: "健康检查", Action: "exec", Cmd: `Invoke-WebRequest -UseBasicParsing http://localhost:${port}/health | Select -Expand StatusCode`,
				Timeout: 20, Retry: 5, Delay: "3s"},
		},
	}
}

// zipNodePlaybook zip 包部署模板(Node/Electron 类项目,会话验证模式)。
//
// 关键细节(每条都踩过):
//   - robocopy 退出码 0-7 都是成功(1=有文件复制),必须归一化 exit code,
//     否则引擎按非零判失败
//   - /XD 排除运行时目录与 .env,防镜像同步清掉远端运行态数据
//   - npm 用国内镜像,长步骤 timeout 必须调大(默认 60s 会中途杀树)
//   - 重启用 Restart-ScheduledTask(原生 cmdlet;schtasks /create 被
//     命令策略拦截——Register-ScheduledTask 创建,Restart 维持)
//   - 健康检查 retry+delay 组合覆盖服务启动窗口
func zipNodePlaybook(name string) *PlayBook {
	return &PlayBook{
		Name:      name,
		Target:    "agent-YOUR-AGENT-ID",
		Workspace: `D:\deploy-staging`,
		Vars: map[string]string{
			"app_dir":    `D:\myapp`,
			"zip_name":   "app.zip",
			"node_dir":   `D:\nodejs`,
			"task_name":  "MyAppTask",
			"health_url": "http://localhost:3100/health",
		},
		Steps: []PlayStep{
			{Name: "上传 zip", Action: "upload", Src: "./dist/app.zip", Dst: "${zip_name}"},
			{Name: "解压到暂存", Action: "exec",
				Cmd:     `Expand-Archive -Path '${workspace}/${zip_name}' -DestinationPath '${workspace}/new' -Force`,
				Timeout: 300},
			{Name: "镜像同步到应用目录", Action: "exec",
				Cmd: `robocopy '${workspace}/new' '${app_dir}' /MIR /XD runtime node_modules .git /XF .env; ` +
					`if ($LASTEXITCODE -ge 8) { exit 1 } else { exit 0 }`,
				Timeout: 600},
			{Name: "安装依赖", Action: "exec",
				Cmd: `$env:NPM_CONFIG_REGISTRY='https://registry.npmmirror.com'; Set-Location '${app_dir}'; ` +
					`& '${node_dir}/npm.cmd' install --omit=dev; if ($LASTEXITCODE -ne 0) { exit 1 }`,
				Timeout: 900},
			{Name: "重启计划任务", Action: "exec",
				Cmd:     `Restart-ScheduledTask -TaskName '${task_name}' -ErrorAction Stop; Start-Sleep -Seconds 3`,
				Timeout: 120},
			{Name: "健康检查", Action: "exec",
				Cmd:     `(Invoke-WebRequest -UseBasicParsing -TimeoutSec 5 '${health_url}').StatusCode`,
				Timeout: 30, Retry: 10, Delay: "3s"},
		},
	}
}
