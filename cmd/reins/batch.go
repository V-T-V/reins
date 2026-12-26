// CLI batch 子命令 —— 异步批量分发批次的查询与跟踪(P0-1)。
//
//	reins batch start --tag env=prod -c "Get-Date"   # 提交异步批次(带重试+进度)
//	reins batch status <batch_id>                     # 进度快照
//	reins batch watch <batch_id>                      # 实时跟踪到终态
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func cmdBatch(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins batch <start|status|watch> [args]")
	}
	switch args[0] {
	case "start":
		return batchStart(cfg, args[1:])
	case "status":
		return batchStatus(cfg, args[1:])
	case "watch":
		return batchWatch(cfg, args[1:])
	default:
		return fmt.Errorf("未知子命令: %s (可用: start status watch)", args[0])
	}
}

// batchStart POST /api/batch —— 提交异步批次。
func batchStart(cfg config, args []string) error {
	fs := flag.NewFlagSet("batch start", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	tag := fs.String("tag", "", "目标 Agent 标签(必填,如 env=prod)")
	taskType := fs.String("t", "powershell", "任务类型")
	command := fs.String("c", "", "PowerShell 命令")
	payloadFile := fs.String("f", "", "从 JSON 文件读取 payload")
	timeout := fs.Int("timeout", 60, "单任务超时秒数")
	maxRetries := fs.Int("retries", 2, "投递失败重试次数(指数退避)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tag == "" {
		return errors.New("-tag <标签> 必填,如 -tag env=prod")
	}
	payload, err := buildPayload(*taskType, *command, "", *payloadFile, "")
	if err != nil {
		return err
	}
	body := map[string]any{
		"tag":         *tag,
		"type":        *taskType,
		"payload":     payload,
		"timeout":     *timeout,
		"max_retries": *maxRetries,
	}
	var resp struct {
		BatchID    string `json:"batch_id"`
		Total      int    `json:"total"`
		Progress   string `json:"progress"`
		MaxRetries int    `json:"max_retries"`
	}
	if err := apiPost(cfg, "/api/batch", body, &resp); err != nil {
		return err
	}
	if jsonMode {
		outputJSON(resp)
		return nil
	}
	fmt.Printf("✅ 批次已提交(异步)\n")
	fmt.Printf("   批次 ID: %s\n", resp.BatchID)
	fmt.Printf("   目标数: %d\n", resp.Total)
	fmt.Printf("   跟踪:   reins batch watch %s\n", resp.BatchID)
	return nil
}

// batchStatus GET /api/batch/{id} —— 单次快照。
func batchStatus(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins batch status <batch_id>")
	}
	snap, err := fetchBatch(cfg, args[0])
	if err != nil {
		return err
	}
	if jsonMode {
		outputJSON(snap)
		return nil
	}
	printBatchProgress(snap)
	return nil
}

// batchWatchPollInterval `batch watch` 两次查询之间的间隔(用例调短)。
var batchWatchPollInterval = time.Second

// batchWatch 轮询跟踪到终态(比 SSE 简单可靠,输出同一条进度行刷新)。
func batchWatch(cfg config, args []string) error {
	if len(args) == 0 {
		return errors.New("用法: reins batch watch <batch_id>")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return batchWatchCtx(cfg, args[0], ctx)
}

// batchWatchCtx 跟踪的主体;ctx 被取消 = 用户 Ctrl+C 中断。
//
// 退出码跟着结局走(2026-12-26 起,第五轮第三十批;和 task run / dag status -w 一致):批次终态里有目标失败 → 2「任务执行失败」;
// 跟踪被中断 → 3(批次可能还在跑);全部成功 → 0。此前一律返回 nil、退出码 0。
//
// 「失败」从第五轮第三十一批起是任务的执行结果(投递失败、执行失败、被取消、超时没有结果都算):
// Relay 在每个目标都有了结局之后才把批次标成 finished,跟到终态 = 跟到各台机器都跑完。
// 此前批次的 succeeded / failed 只数投递——命令在目标上跑失败了,这里也是「成功 100%」、退出码 0。
func batchWatchCtx(cfg config, batchID string, ctx context.Context) error {
	if !jsonMode {
		fmt.Printf("跟踪批次 %s (Ctrl+C 中止)...\n", batchID)
	}
	for {
		snap, err := fetchBatch(cfg, batchID)
		if err != nil {
			return err
		}
		status, _ := snap["status"].(string)
		finished := status == "finished"
		if jsonMode {
			if finished {
				outputJSON(snap)
			}
		} else {
			printBatchProgress(snap)
		}
		if finished {
			if failed, _ := snap["failed"].(float64); failed > 0 {
				ok, total := snap["succeeded"], snap["total"]
				return errTaskFailed(fmt.Sprintf("批次 %s 没有全部成功:成功 %.0f / 失败 %.0f / 共 %.0f(-o json 的 states 里每个目标的 Error 写明原因)", batchID, ok, failed, total))
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return errWaitTimeout("跟踪被中断,批次可能仍在运行,可用 `reins batch status " + batchID + "` 稍后查询")
		case <-time.After(batchWatchPollInterval):
		}
	}
}

// fetchBatch 拉取批次快照(宽松 map,字段由 Relay 定义)。
func fetchBatch(cfg config, batchID string) (map[string]any, error) {
	var snap map[string]any
	if err := apiGet(cfg, "/api/batch/"+url.PathEscape(batchID), &snap); err != nil {
		return nil, err
	}
	return snap, nil
}

// printBatchProgress 人类可读进度行。成功 / 失败数的是任务的执行结果(第五轮第三十一批起);
// 「在跑」是已投递、还没出结果的目标数——它归零之前批次不会 finished。
func printBatchProgress(snap map[string]any) {
	status, _ := snap["status"].(string)
	total, _ := snap["total"].(float64)
	ok, _ := snap["succeeded"].(float64)
	fail, _ := snap["failed"].(float64)
	running, _ := snap["executing"].(float64)
	pending, _ := snap["pending"].(float64)
	pct, _ := snap["percent"].(float64)
	eta, _ := snap["eta_ms"].(float64)
	fmt.Printf("\r[%s] 已出结果 %v/%v 成功 %v | 失败 %v | 在跑 %v | 待投 %v | %.0f%% | ETA %vms   ",
		statusLabel(status), ok+fail, total, ok, fail, running, pending, pct, eta)
	if status == "finished" {
		fmt.Println()
		if sr, okv := snap["success_rate"].(float64); okv {
			fmt.Printf("完成: 成功率 %.0f%%\n", sr*100)
		}
	}
}

func statusLabel(s string) string {
	if s == "finished" {
		return "✅ 完成"
	}
	return "⏳ 运行"
}
