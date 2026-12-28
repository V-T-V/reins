package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// `dag status <id> -w` 的四条(2026-12-26 起,第五轮第二十九批):
//   - `-w` 写在 ID 后面也认。文档、用法说明、`dag apply` 打印的提示都是这个写法,可 flag 包遇到第一个位置参数就停——
//     以前被悄悄忽略,只查一次就退出 0,看起来像「编排已经结束」;
//   - 编排没全部成功(有节点失败或被跳过)→ 以错误收尾,退出码 2「任务执行失败」(和 task run 同一个)。此前照常退出 0,
//     脚本里 `dag status -w <id> && 下一步` 接不住失败的编排;
//   - 文本模式只在上一次打印之后有节点变了状态时才重打,终态那一回一定打。此前每秒把整张节点表重打一遍;
//   - JSON 模式只在终态输出一份文档(原本就是这样;重写打印逻辑之后拿它守着)。
// 不带 -w 是一次状态查询,不评判编排成败。

// dagSnapshot 拼一张编排快照(字段同 GET /api/dag/{id}):nodes 是「节点 ID → 状态」。
func dagSnapshot(status string, nodes map[string]string, succeeded, failed, skipped int) map[string]any {
	ns := make([]any, 0, len(nodes))
	for _, id := range slices.Sorted(maps.Keys(nodes)) { // 顺序固定:和 Relay 一样按 ID 排
		ns = append(ns, map[string]any{"id": id, "status": nodes[id]})
	}
	snap := map[string]any{"dag_id": "dag-1", "name": "upgrade-flow", "status": status, "nodes": ns}
	if status == "finished" {
		snap["succeeded"], snap["failed"], snap["skipped"] = succeeded, failed, skipped
		snap["success"] = failed == 0 && skipped == 0
		snap["start_order"] = []any{}
	}
	return snap
}

// serveDAG 假 Relay 的 GET /api/dag/dag-1:按次序回这几张快照,回完之后一直回最后一张。
func serveDAG(t *testing.T, fr *fakeRelay, snaps ...map[string]any) {
	t.Helper()
	var n int
	fr.on("GET", "/api/dag/dag-1", func(w http.ResponseWriter, _ *http.Request) {
		i := n
		n++
		if i >= len(snaps) {
			i = len(snaps) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snaps[i])
	})
}

// fastDAGPoll 把 -w 的轮询间隔调短(用例里别真睡 1 秒)。
func fastDAGPoll(t *testing.T) {
	t.Helper()
	old := dagStatusPollInterval
	dagStatusPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { dagStatusPollInterval = old })
}

// TestDAGStatusWatchFlagAfterTheIDIsHonoured 文档里的写法 `dag status <dag_id> -w`:要一直查到终态。
// 修前 -w 被忽略,打出第一张「进行中」的快照就返回 nil。
func TestDAGStatusWatchFlagAfterTheIDIsHonoured(t *testing.T) {
	fastDAGPoll(t)
	fr := newFakeRelay(t)
	running := dagSnapshot("running", map[string]string{"backup": "running", "deploy": ""}, 0, 0, 0)
	serveDAG(t, fr, running, running, running,
		dagSnapshot("finished", map[string]string{"backup": "succeeded", "deploy": "succeeded"}, 2, 0, 0))
	var err error
	out := captureStdout(t, func() { err = dagStatusCmd(fr.cfg(), []string{"dag-1", "-w"}) })
	if err != nil {
		t.Fatalf("-w 应返回 nil,实际 %v", err)
	}
	if !strings.Contains(out, "汇总: 成功 2 | 失败 0 | 跳过 0") {
		t.Fatalf("文档写法的 -w 应等到终态再退出,实际只打了:\n%s", out)
	}
}

// TestDAGStatusWatchReportsAFailedFlowByExitCode 编排没全部成功,-w 要以错误收尾(退出码 2);
// `-w` 写在 ID 前后都一样。修前照常返回 nil、退出码 0。
func TestDAGStatusWatchReportsAFailedFlowByExitCode(t *testing.T) {
	forms := []struct {
		name string
		args []string
	}{
		{"-w 在 ID 后面(文档写法)", []string{"dag-1", "-w"}},
		{"-w 在 ID 前面", []string{"-w", "dag-1"}},
	}
	cases := []struct {
		name            string
		nodes           map[string]string
		succeeded       int
		failed, skipped int
	}{
		{"有节点失败", map[string]string{"backup": "succeeded", "deploy": "failed", "verify": "skipped"}, 1, 1, 1},
		{"只有节点被跳过", map[string]string{"backup": "succeeded", "deploy": "skipped"}, 1, 0, 1},
	}
	for _, form := range forms {
		for _, tc := range cases {
			t.Run(form.name+" / "+tc.name, func(t *testing.T) {
				silenceStdout(t)
				fr := newFakeRelay(t)
				serveDAG(t, fr, dagSnapshot("finished", tc.nodes, tc.succeeded, tc.failed, tc.skipped))
				err := dagStatusCmd(fr.cfg(), form.args)
				if err == nil {
					t.Fatalf("编排没全部成功,-w 应以错误收尾,实际返回 nil")
				}
				if code := exitCodeFor(err); code != exitTaskFail {
					t.Fatalf("退出码应是 %d(任务执行失败,和 task run 同一个),实际 %d:%v", exitTaskFail, code, err)
				}
				for _, want := range []string{"dag-1", "没有全部成功", fmt.Sprintf("成功 %d", tc.succeeded), fmt.Sprintf("失败 %d", tc.failed), fmt.Sprintf("跳过 %d", tc.skipped)} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("错误应含 %q,实际 %v", want, err)
					}
				}
			})
		}
	}
}

// TestDAGStatusWatchEndsWithZeroWhenEverythingSucceeded 全部成功:-w 返回 nil(退出码 0),打印终态那一回。
// 终态前面特意放一张「节点都已经到了终态、编排整体还没结束」的快照:终态那一回不因为「和上一张一样」被省掉。
func TestDAGStatusWatchEndsWithZeroWhenEverythingSucceeded(t *testing.T) {
	fastDAGPoll(t)
	fr := newFakeRelay(t)
	serveDAG(t, fr,
		dagSnapshot("running", map[string]string{"backup": "running", "deploy": ""}, 0, 0, 0),
		dagSnapshot("running", map[string]string{"backup": "succeeded", "deploy": "running"}, 0, 0, 0),
		dagSnapshot("running", map[string]string{"backup": "succeeded", "deploy": "succeeded"}, 0, 0, 0),
		dagSnapshot("finished", map[string]string{"backup": "succeeded", "deploy": "succeeded"}, 2, 0, 0))
	var err error
	out := captureStdout(t, func() { err = dagStatusCmd(fr.cfg(), []string{"-w", "dag-1"}) })
	if err != nil {
		t.Fatalf("全部成功的编排 -w 应返回 nil,实际 %v", err)
	}
	if !strings.Contains(out, "汇总: 成功 2 | 失败 0 | 跳过 0") {
		t.Fatalf("应打印终态的汇总行,实际:\n%s", out)
	}
}

// TestDAGStatusOnceIsJustAQuery 不带 -w 是一次状态查询:编排失败了也不是命令出错(退出码 0)。
func TestDAGStatusOnceIsJustAQuery(t *testing.T) {
	fr := newFakeRelay(t)
	serveDAG(t, fr, dagSnapshot("finished", map[string]string{"backup": "failed"}, 0, 1, 0))
	var err error
	captureStdout(t, func() { err = dagStatusCmd(fr.cfg(), []string{"dag-1"}) })
	if err != nil {
		t.Fatalf("不带 -w 的状态查询不该因为编排失败而报错,实际 %v", err)
	}
}

// TestDAGStatusRejectsUnknownFlags ID 后面跟了别的 flag(拼错的 -W / --wait)要报错,不能悄悄忽略
// (修前 -w 就是这样被忽略的)。写在 ID 前面的未知 flag 由 flag 包自己报错。
func TestDAGStatusRejectsUnknownFlags(t *testing.T) {
	fr := newFakeRelay(t)
	serveDAG(t, fr, dagSnapshot("finished", map[string]string{"backup": "succeeded"}, 1, 0, 0))
	for _, args := range [][]string{{"dag-1", "--wait"}, {"dag-1", "-W"}} {
		err := dagStatusCmd(fr.cfg(), args)
		if err == nil || !strings.Contains(err.Error(), "未知参数") {
			t.Fatalf("%v 应报「未知参数」,实际 %v", args, err)
		}
	}
	if err := dagStatusCmd(fr.cfg(), []string{"--wait", "dag-1"}); err == nil {
		t.Fatal("ID 前面的未知 flag 也该报错(flag 包自己报)")
	}
}

// TestDAGStatusWatchPrintsOnlyWhenSomethingChanges 轮询期间(文本模式)状态没变不重打。
// 修前每秒把整张节点表重打一遍(这里 7 次查询打 7 遍)。
func TestDAGStatusWatchPrintsOnlyWhenSomethingChanges(t *testing.T) {
	fastDAGPoll(t)
	fr := newFakeRelay(t)
	running := func() map[string]any {
		return dagSnapshot("running", map[string]string{"backup": "running", "deploy": ""}, 0, 0, 0)
	}
	serveDAG(t, fr, running(), running(), running(), running(),
		dagSnapshot("running", map[string]string{"backup": "succeeded", "deploy": "running"}, 0, 0, 0),
		dagSnapshot("running", map[string]string{"backup": "succeeded", "deploy": "running"}, 0, 0, 0),
		dagSnapshot("finished", map[string]string{"backup": "succeeded", "deploy": "succeeded"}, 2, 0, 0))
	var err error
	out := captureStdout(t, func() { err = dagStatusCmd(fr.cfg(), []string{"-w", "dag-1"}) })
	if err != nil {
		t.Fatalf("-w 应返回 nil,实际 %v", err)
	}
	if got := strings.Count(out, "编排 upgrade-flow"); got != 3 {
		t.Fatalf("节点表应打 3 次(第一张 / backup 成功 / 终态),实际 %d 次:\n%s", got, out)
	}
}

// TestDAGStatusWatchJSONPrintsExactlyOneDocument JSON 模式下 -w 只在终态输出一份文档(整段输出是合法 JSON)。
func TestDAGStatusWatchJSONPrintsExactlyOneDocument(t *testing.T) {
	fastDAGPoll(t)
	jsonMode = true
	fr := newFakeRelay(t)
	running := dagSnapshot("running", map[string]string{"backup": "running", "deploy": ""}, 0, 0, 0)
	serveDAG(t, fr, running, running, running,
		dagSnapshot("finished", map[string]string{"backup": "succeeded", "deploy": "succeeded"}, 2, 0, 0))
	var err error
	out := captureStdout(t, func() { err = dagStatusCmd(fr.cfg(), []string{"-w", "dag-1"}) })
	if err != nil {
		t.Fatalf("-w 应返回 nil,实际 %v", err)
	}
	var doc map[string]any
	if jerr := json.Unmarshal([]byte(out), &doc); jerr != nil {
		t.Fatalf("JSON 输出应恰好是一份文档,实际解析失败: %v\n%s", jerr, out)
	}
	if doc["status"] != "finished" || doc["succeeded"] != float64(2) {
		t.Fatalf("应输出终态那一张,实际 %v", doc)
	}
}
