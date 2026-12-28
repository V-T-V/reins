// CLI bootstrap 命令:从 Relay 获取一行安装命令(方案 B 远程部署)。
//
// 用法:
//
//	reins bootstrap                      # 自动用本机 IP
//	reins bootstrap --host 203.0.113.10 # 指定公网 IP
//	reins bootstrap --port 443           # 指定端口
//
// 输出一行可直接复制粘贴到目标 Win10 执行的 PowerShell 命令。
package main

import (
	"flag"
	"fmt"
)

// cmdBootstrap 从 Relay 获取一行安装命令。
func cmdBootstrap(cfg config, args []string) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	host := fs.String("host", "", "覆盖自动检测的本机 IP(部署到公网时指定公网 IP)")
	port := fs.String("port", "", "覆盖端口")
	dev := fs.Bool("dev", false, "生成 dev 模式免 Token 命令")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// 构造查询参数
	path := "/api/bootstrap"
	q := []byte{}
	addParam := func(k, v string) {
		if v == "" {
			return
		}
		if len(q) == 0 {
			q = append(q, '?')
		} else {
			q = append(q, '&')
		}
		q = append(q, []byte(k+"="+v)...)
	}
	addParam("host", *host)
	addParam("port", *port)
	if *dev {
		addParam("dev", "1")
	}

	var info struct {
		ServerURL        string `json:"server_url"`
		RelayURL         string `json:"relay_url"`
		Token            string `json:"token"`
		OneLineCmd       string `json:"one_line_cmd"`
		OneLineDevCmd    string `json:"one_line_dev_cmd"`
		AgentBinaryReady bool   `json:"agent_binary_ready"`
		InstallScriptURL string `json:"install_script_url"`
		AgentDownloadURL string `json:"agent_download_url"`
	}
	if err := apiGet(cfg, path+string(q), &info); err != nil {
		return fmt.Errorf("获取 bootstrap 信息失败: %w", err)
	}

	if jsonMode {
		outputJSON(info)
		return nil
	}
	textln("═══════════════════════════════════════════════════════════════")
	textln(" reins 一行命令远程部署")
	textln("═══════════════════════════════════════════════════════════════")
	textf("Server:        %s\n", info.ServerURL)
	textf("Relay:         %s\n", info.RelayURL)
	if info.Token != "" {
		masked := info.Token
		if len(masked) > 8 {
			masked = masked[:6] + "..." + masked[len(masked)-4:]
		}
		textf("Token:         %s\n", masked)
	}
	textf("Agent 二进制:  ")
	if info.AgentBinaryReady {
		textln("✅ 已就绪 (", info.AgentDownloadURL, ")")
	} else {
		textln("⚠️  未就绪(需把 agent.exe 拷到 Relay 的 dl/ 目录)")
	}
	textln("═══════════════════════════════════════════════════════════════")
	textln()
	textln("👉 在目标 Win10 机器(管理员 PowerShell)执行:")
	textln()
	if *dev || info.Token == "" {
		textln("   " + info.OneLineDevCmd)
	} else {
		textln("   " + info.OneLineCmd)
	}
	textln()
	textln("═══════════════════════════════════════════════════════════════")
	if !info.AgentBinaryReady {
		textln()
		textln("⚠️  Agent 二进制未就绪,需先准备:")
		textln("   1. 编译: ./scripts/build-all.sh")
		textln("   2. 确认 bin/dl/reins-agent.exe 存在")
		textln("   3. 重启 Relay")
	}
	return nil
}
