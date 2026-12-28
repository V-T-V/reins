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
//
// 路径一律按字面量转义交给远端(修前 get / backup / diff 是 `'%s'` 直接拼,config set 早已如此);
// 平台查不到时两种方言都试;文件不存在是错误,不是一段空输出。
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
	if err := validNoControl("路径", filePath); err != nil {
		return err
	}
	res, err := runOpsDialectFull(cfg, agentID, configGetPS(filePath), configGetSh(filePath), 10)
	if err != nil {
		return fmt.Errorf("读取 %s 失败: %w", filePath, err)
	}
	if jsonMode {
		outputOpsJSON(res) // 文件内容在 stdout 字段里(文件本身是 JSON 时就是那份 JSON)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// configGetPS / configGetSh 读出整个文件;文件不存在(或是个目录)就失败。
func configGetPS(file string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Get-Content -LiteralPath %s`, psQuote(file))
}

func configGetSh(file string) string {
	return fmt.Sprintf(`cat -- %s`, shQuote(file))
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

	linux := usesShDialect(cfg, agentID)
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
	if jsonMode {
		outputJSON(map[string]string{"agent_id": agentID, "file": filePath, "key": key, "value": val, "backup": filePath + ".bak"})
		return nil
	}
	textf("✅ 配置已更新: %s = %s (备份: %s.bak)\n", key, val, filePath)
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
	if err := validNoControl("路径", filePath); err != nil {
		return err
	}
	bakPath := filePath + ".bak"
	// 与 config set 改之前做的备份是同一段脚本:文件不存在就失败,不新建一个空的 .bak。
	if _, err := runOpsDialect(cfg, agentID, configBackupPS(filePath), configBackupSh(filePath), 10); err != nil {
		return fmt.Errorf("备份 %s 失败: %w", filePath, err)
	}
	if jsonMode {
		outputJSON(map[string]string{"agent_id": agentID, "file": filePath, "backup": bakPath})
		return nil
	}
	textf("✅ 已备份: %s → %s\n", filePath, bakPath)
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
	for _, f := range []string{file1, file2} {
		if err := validNoControl("路径", f); err != nil {
			return err
		}
	}
	res, err := runOpsDialectFull(cfg, agentID, configDiffPS(file1, file2), configDiffSh(file1, file2), 15)
	if err != nil {
		return fmt.Errorf("比较 %s 与 %s 失败: %w", file1, file2, err)
	}
	if jsonMode {
		outputOpsJSON(res) // 两个文件内容相同时是 {"stdout": "", …}
		return nil
	}
	if strings.TrimSpace(res.Stdout) == "" {
		textf("（%s 与 %s 内容相同）\n", file1, file2)
		return nil
	}
	textln(res.Stdout)
	return nil
}

// configDiffPS / configDiffSh 比较两个文件。diff 退出码 1 是「有差异」不是错误,只有 ≥ 2
// (文件不存在等)才算失败——修前 sh 侧是 `diff …; true`,文件不存在也退出 0、输出为空。
func configDiffPS(file1, file2 string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; Compare-Object (Get-Content -LiteralPath %s) (Get-Content -LiteralPath %s) | Format-Table -AutoSize | Out-String`,
		psQuote(file1), psQuote(file2))
}

func configDiffSh(file1, file2 string) string {
	return fmt.Sprintf(`diff -u -- %s %s; rc=$?; [ "$rc" -le 1 ]`, shQuote(file1), shQuote(file2))
}
