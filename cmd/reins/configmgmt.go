// CLI config 命令 — 远端配置文件管理(F7 扩展)。
//
// 用途:读取/修改/比对远端配置文件(INI/JSON/YAML/XML)。
// 修改前自动备份(.bak),支持 diff 查看。
//
// 用法:
//
//	reins config get -a <agent> <file>
//	reins config set -a <agent> <file> <key=value>     (INI 格式)
//	reins config backup -a <agent> <file>
//	reins config diff -a <agent> <file1> <file2>
package main

import (
	"fmt"
	"strings"
)

// cmdConfigMgmt config 子命令入口(避免与全局 config 类型冲突)。
func cmdConfigMgmt(cfg config, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: reins config <get|set|backup|diff> -a <agent> [file]")
	}
	switch args[0] {
	case "get", "read", "cat":
		return configGet(cfg, args[1:])
	case "set", "edit":
		return configSet(cfg, args[1:])
	case "backup", "bak":
		return configBackup(cfg, args[1:])
	case "diff", "compare":
		return configDiff(cfg, args[1:])
	default:
		return fmt.Errorf("未知 config 子命令: %s (可用: get set backup diff)", args[0])
	}
}

// configGet 读取配置文件。
func configGet(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	filePath := firstPos(a)
	if agentID == "" || filePath == "" {
		return fmt.Errorf("用法: reins config get -a <agent> <file>")
	}
	var stdout string
	if isLinuxAgent(cfg, agentID) {
		stdout, err = runOpsScript(cfg, agentID, fmt.Sprintf("cat '%s' 2>/dev/null", filePath), 10)
	} else {
		stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("Get-Content '%s' -ErrorAction SilentlyContinue", filePath), 10)
	}
	if err != nil {
		return err
	}
	fmt.Println(stdout)
	return nil
}

// configSet 修改 INI 格式配置(key=value)。
//
// 脚本见 config_set.go。备份与修改任一步失败都如实返回错误——此前两步的错误都被丢弃,
// Agent 离线 / 路径被策略拒绝 / 脚本语法错误时照样打印「配置已更新」。
func configSet(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	filePath := firstPos(a)
	kv := secondPos(a)
	if agentID == "" || filePath == "" || kv == "" || !strings.Contains(kv, "=") {
		return fmt.Errorf("用法: reins config set -a <agent> <file> <key=value>")
	}
	parts := strings.SplitN(kv, "=", 2)
	key := parts[0]
	val := parts[1]
	if key == "" {
		return fmt.Errorf("键不能为空: %q", kv)
	}

	linux := isLinuxAgent(cfg, agentID)
	// 1. 备份:失败就不动原文件
	if linux {
		_, err = runOpsScript(cfg, agentID, configBackupSh(filePath), 5)
	} else {
		_, err = runOpsTask(cfg, agentID, configBackupPS(filePath), 5)
	}
	if err != nil {
		return fmt.Errorf("备份失败,未修改 %s: %w", filePath, err)
	}
	// 2. 修改
	var stdout string
	if linux {
		stdout, err = runOpsScript(cfg, agentID, configSetSh(filePath, key, val), 10)
	} else {
		stdout, err = runOpsTask(cfg, agentID, configSetPS(filePath, key, val), 10)
	}
	if err != nil {
		return fmt.Errorf("修改失败(原文件未动,备份在 %s.bak): %w\n%s", filePath, err, stdout)
	}
	if !strings.Contains(stdout, "updated") {
		return fmt.Errorf("修改失败(原文件未动,备份在 %s.bak): Agent 没有确认更新\n%s", filePath, stdout)
	}
	fmt.Printf("✅ 配置已更新: %s = %s (备份: %s.bak)\n", key, val, filePath)
	return nil
}

// configBackup 备份配置文件。
func configBackup(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	filePath := firstPos(a)
	if agentID == "" || filePath == "" {
		return fmt.Errorf("用法: reins config backup -a <agent> <file>")
	}
	ts := "bak"
	bakPath := filePath + "." + ts
	if isLinuxAgent(cfg, agentID) {
		_, err = runOpsScript(cfg, agentID, fmt.Sprintf("cp '%s' '%s'", filePath, bakPath), 10)
	} else {
		_, err = runOpsTask(cfg, agentID, fmt.Sprintf("Copy-Item '%s' '%s' -Force", filePath, bakPath), 10)
	}
	if err != nil {
		return err
	}
	fmt.Printf("✅ 已备份: %s → %s\n", filePath, bakPath)
	return nil
}

// configDiff 比较两个配置文件。
func configDiff(cfg config, args []string) error {
	a, err := parseArgs(&cfg, args, "-a")
	if err != nil {
		return err
	}
	agentID := a.Get("-a")
	file1 := firstPos(a)
	file2 := secondPos(a)
	if agentID == "" || file1 == "" || file2 == "" {
		return fmt.Errorf("用法: reins config diff -a <agent> <file1> <file2>")
	}
	var stdout string
	if isLinuxAgent(cfg, agentID) {
		stdout, err = runOpsScript(cfg, agentID, fmt.Sprintf("diff -u '%s' '%s' 2>/dev/null; true", file1, file2), 15)
	} else {
		stdout, err = runOpsTask(cfg, agentID, fmt.Sprintf("Compare-Object (Get-Content '%s') (Get-Content '%s') | Format-Table -AutoSize | Out-String", file1, file2), 15)
	}
	if err != nil {
		return err
	}
	fmt.Println(stdout)
	return nil
}
