// CLI dag 子命令 —— DAG 编排的提交与查询(v4.6)。
//
//	reins dag apply -f flow.json [-name 升级流程] [-concurrency 2]  # 提交编排(异步)
//	reins dag list                                                  # 编排列表
//	reins dag status <dag_id> [-w]                                  # 状态快照(-w 轮询到终态)
//
// flow.json 结构(与 POST /api/dag 请求体同款):
//
//	{"name":"upgrade","max_concurrency":2,"nodes":[
//	  {"id":"backup","tag":"env=prod","type":"powershell","payload":{"command":"..."},"timeout":60},
//	  {"id":"upgrade","deps":["backup"],"tag":"env=prod","type":"powershell","payload":{"command":"..."}},
//	  {"id":"alert","deps":["upgrade"],"agent_id":"ops-1","type":"http","payload":{},"continue_on_error":true}
//	]}
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

func cmdDAG(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins dag <apply|list|status> [args]")
	}
	switch args[0] {
	case "apply":
		return dagApply(cfg, args[1:])
	case "list":
		return dagList(cfg, args[1:])
	case "status":
		return dagStatusCmd(cfg, args[1:])
	default:
		return fmt.Errorf("未知子命令: %s (可用: apply list status)", args[0])
	}
}

// dagApply POST /api/dag —— 从 JSON 文件提交 DAG 编排。
func dagApply(cfg config, args []string) error {
	fs := flag.NewFlagSet("dag apply", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	file := fs.String("f", "", "DAG 定义 JSON 文件(必填)")
	name := fs.String("name", "", "编排名(覆盖文件内 name)")
	concurrency := fs.Int("concurrency", 0, "并发上限(覆盖文件内 max_concurrency)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("-f <DAG 定义文件> 必填")
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return fmt.Errorf("读取 DAG 定义失败: %w", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return fmt.Errorf("解析 DAG 定义失败: %w", err)
	}
	if _, ok := body["nodes"]; !ok {
		return errors.New("DAG 定义缺少 nodes 字段")
	}
	if *name != "" {
		body["name"] = *name
	}
	if *concurrency > 0 {
		body["max_concurrency"] = *concurrency
	}
	var resp struct {
		DagID     string `json:"dag_id"`
		Name      string `json:"name"`
		NodeCount int    `json:"node_count"`
		Status    string `json:"status"`
	}
	if err := apiPost(cfg, "/api/dag", body, &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp)
		return nil
	}
	fmt.Printf("✅ 编排已提交(异步)\n")
	fmt.Printf("   编排 ID: %s\n", resp.DagID)
	fmt.Printf("   名称:   %s(%d 节点)\n", resp.Name, resp.NodeCount)
	fmt.Printf("   跟踪:   reins dag status %s -w\n", resp.DagID)
	return nil
}

// dagList GET /api/dag —— 编排列表。
func dagList(cfg config, args []string) error {
	_ = args
	var resp struct {
		Dags []struct {
			ID    string `json:"dag_id"`
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"dags"`
		Count int `json:"count"`
	}
	if err := apiGet(cfg, "/api/dag", &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp)
		return nil
	}
	if resp.Count == 0 {
		fmt.Println("(无编排记录)")
		return nil
	}
	fmt.Printf("%-32s %-10s %s\n", "DAG_ID", "STATE", "NAME")
	for _, d := range resp.Dags {
		fmt.Printf("%-32s %-10s %s\n", d.ID, d.State, d.Name)
	}
	return nil
}

// dagStatusPollInterval `dag status -w` 两次查询之间的间隔(用例调短)。
var dagStatusPollInterval = time.Second

// dagStatusCmd GET /api/dag/{id} —— 状态快照;-w 轮询到终态。
//
// -w 的四条(2026-12-26 起,第五轮第二十九批):
//   - 写在 ID 后面也认——文档、用法说明、dag apply 打印的提示都是 `dag status <dag_id> -w`。flag 包遇到第一个
//     位置参数就停,以前这个 -w 被悄悄忽略,只查一次就退出 0,看起来像「编排已经结束」;
//   - 编排没全部成功(有节点失败或被跳过)→ 以错误收尾,退出码 2「任务执行失败」(和 task run 同一个);以前照常退出 0;
//   - 文本模式只在上一次打印之后有节点变了状态时才重打,终态那一回一定打;以前每秒把整张节点表重打一遍;
//   - JSON 模式只在终态输出一份文档(没变)。
//
// 不带 -w 是一次状态查询,不评判编排成败。
func dagStatusCmd(cfg config, args []string) error {
	fs := flag.NewFlagSet("dag status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	watch := fs.Bool("w", false, "轮询直到终态")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var positional []string
	for _, a := range fs.Args() {
		switch {
		case a == "-w" || a == "--w":
			*watch = true
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("未知参数: %s(dag status 只认 -w)", a)
		default:
			positional = append(positional, a)
		}
	}
	if len(positional) == 0 {
		return errors.New("用法: reins dag status <dag_id> [-w]")
	}
	dagID := positional[0]
	var snap map[string]any
	lastPrinted := ""
	for {
		var err error
		if snap, err = fetchDAG(cfg, dagID); err != nil {
			return err
		}
		status, _ := snap["status"].(string)
		finished := status == "finished"
		printIt := !*watch || finished // 一次性查询、或者轮询到了终态:一定打印
		if !printIt && !jsonMode {     // 轮询中(JSON 模式什么都不打):文本模式有节点变了状态才重打
			printIt = dagSnapshotSignature(snap) != lastPrinted
		}
		if printIt {
			if jsonMode {
				outputJSON(snap)
			} else {
				printDAGStatus(snap)
			}
			lastPrinted = dagSnapshotSignature(snap)
		}
		if !*watch || finished {
			break
		}
		time.Sleep(dagStatusPollInterval)
	}
	failed, _ := snap["failed"].(float64)
	skipped, _ := snap["skipped"].(float64)
	if *watch && (failed > 0 || skipped > 0) {
		succeeded, _ := snap["succeeded"].(float64)
		// 退出码 2(任务执行失败),和 task run 同一个:远端的事没成功;CLI 自身出错才是 1
		return errTaskFailed(fmt.Sprintf("编排 %s 没有全部成功:成功 %.0f / 失败 %.0f / 跳过 %.0f", dagID, succeeded, failed, skipped))
	}
	return nil
}

// dagSnapshotSignature 一张快照「长什么样」:逐节点的 ID 和状态(轮询时拿它比,没变就不重打)。
func dagSnapshotSignature(snap map[string]any) string {
	var b strings.Builder
	nodes, _ := snap["nodes"].([]any)
	for _, n := range nodes {
		m, _ := n.(map[string]any)
		fmt.Fprintf(&b, "%v=%v;", m["id"], m["status"])
	}
	return b.String()
}

// fetchDAG 拉取编排快照(宽松 map,字段由 Relay 定义)。
func fetchDAG(cfg config, dagID string) (map[string]any, error) {
	var snap map[string]any
	if err := apiGet(cfg, "/api/dag/"+url.PathEscape(dagID), &snap); err != nil {
		return nil, err
	}
	return snap, nil
}

// printDAGStatus 人类可读的编排状态(逐节点)。
func printDAGStatus(snap map[string]any) {
	status, _ := snap["status"].(string)
	name, _ := snap["name"].(string)
	fmt.Printf("编排 %s [%s] %s\n", name, status, snap["dag_id"])
	if status == "finished" {
		fmt.Printf("汇总: 成功 %.0f | 失败 %.0f | 跳过 %.0f | start_order=%v\n",
			snap["succeeded"], snap["failed"], snap["skipped"], snap["start_order"])
	}
	nodes, _ := snap["nodes"].([]any)
	for _, n := range nodes {
		m, _ := n.(map[string]any)
		id, _ := m["id"].(string)
		st, _ := m["status"].(string)
		line := fmt.Sprintf("  %-16s %s", id, st)
		if targets, _ := m["targets"].([]any); len(targets) > 0 {
			line += fmt.Sprintf(" targets=%v", targets)
		}
		if errText, _ := m["err"].(string); errText != "" {
			line += " err=" + errText
		}
		fmt.Println(line)
	}
}
