package main

// 结果处理模块的边界守卫(2026-12-31 Relay 架构优化 PR 5):Agent 回来的四种任务帧只在结果处理模块里处理。
// 方案要求「Result Handler 独占回流帧的处理」——读回流帧的入口只有 serveAgent 的分发那一处,别的文件一律走
// r.results() 的方法;结果 / 认领 / 拒收的提交与提交之后的对外效果(计数 / 告警 / 结果帧的广播)只在模块里;
// 归属校验是模块私有的。这几条读的是源文件:改了接线、多出一条绕过模块的路,这里先红。

import (
	"strings"
	"testing"
)

// resultHandlerFiles 结果处理模块的文件:结果(task_result.go)、认领 / 拒收 / 进度(task_frames.go)、归属校验(task_ownership.go)。
var resultHandlerFiles = map[string]bool{"task_result.go": true, "task_frames.go": true, "task_ownership.go": true}

// resultEntries 模块对外的四个入口。
var resultEntries = []string{"OnResult(", "OnAck(", "OnNack(", "OnProgress("}

// TestOnlyTheResultModuleHandlesTaskFrames 四种回流帧的处理入口在模块之外恰好各出现一次,都在 serveAgent 的分发里
// (server.go);修前的名字(onTaskResult 等)不许在别处复活。
func TestOnlyTheResultModuleHandlesTaskFrames(t *testing.T) {
	entry := map[string]int{}
	for name, src := range relaySources(t) {
		if resultHandlerFiles[name] {
			continue
		}
		for _, m := range resultEntries {
			if n := strings.Count(src, "results()."+m); n > 0 {
				entry[m] += n
				if name != "server.go" {
					t.Errorf("%s 调了 results().%s —— 回流帧只能从 serveAgent 的分发交给结果处理模块", name, m)
				}
			}
		}
		for _, old := range []string{"onTaskResult(", "onTaskAck(", "onTaskNack(", "onTaskProgress("} {
			if strings.Contains(src, old) {
				t.Errorf("%s 还在用旧入口 %s —— 回流帧只归结果处理模块(r.results())", name, old)
			}
		}
	}
	for _, m := range resultEntries {
		if entry[m] != 1 {
			t.Errorf("模块之外调 results().%s 的地方应有 1 处(serveAgent 的分发),实际 %d 处", m, entry[m])
		}
	}
}

// TestResultsAreCommittedAndAnnouncedOnlyInTheModule 结果 / 认领 / 拒收的提交(生命周期模块的 Complete / Fail / Acknowledge / Reject)
// 与提交之后的对外效果(三个计数、失败告警、结果帧的广播)只在模块里。四种帧的类型常量在模块之外只许两种写法:
// serveAgent 分发里的 case,与流式接口里「这一帧是不是结果」的比较。
func TestResultsAreCommittedAndAnnouncedOnlyInTheModule(t *testing.T) {
	tokens := map[string][]string{ // 写法 → 模块之外允许的样子
		"lifecycle().Complete(":    nil,
		"lifecycle().Fail(":        nil,
		"lifecycle().Acknowledge(": nil,
		"lifecycle().Reject(":      nil,
		`metrics.Inc("acked")`:     nil,
		`metrics.Inc("nacked")`:    nil,
		`metrics.Inc("completed")`: nil,
		"notifyTaskFailed(":        {"func notifyTaskFailed("},
		"proto.TypeTaskResult":     {"case proto.TypeTaskResult:", "== proto.TypeTaskResult"},
		"proto.TypeTaskAck":        {"case proto.TypeTaskAck:"},
		"proto.TypeTaskNack":       {"case proto.TypeTaskNack:"},
		"proto.TypeTaskProgress":   {"case proto.TypeTaskProgress:"},
	}
	for name, src := range relaySources(t) {
		if resultHandlerFiles[name] {
			continue
		}
		for token, allowed := range tokens {
			stripped := src
			for _, a := range allowed {
				stripped = strings.ReplaceAll(stripped, a, "")
			}
			if strings.Contains(stripped, token) {
				t.Errorf("%s 里有 %s —— 回流帧的提交与提交之后的效果归结果处理模块", name, token)
			}
		}
	}
}

// TestFrameOwnershipIsPrivateToTheResultModule 回流帧的归属校验是模块私有的:帧只能经模块的入口进来,
// 别处不该自己判归属、也不该自己记 task_frame_rejected。
func TestFrameOwnershipIsPrivateToTheResultModule(t *testing.T) {
	private := []string{".owned(", ".owns(", ".rejectForeign(", "taskBelongsTo(", "ownedTask(", "rejectForeignTaskFrame(", `"task_frame_rejected"`}
	for name, src := range relaySources(t) {
		if resultHandlerFiles[name] {
			continue
		}
		for _, token := range private {
			if strings.Contains(src, token) {
				t.Errorf("%s 里有 %s —— 回流帧的归属校验归结果处理模块", name, token)
			}
		}
	}
}

// TestTheResultHandlersMethodsAreNotRelayMethods 结果处理模块的方法挂在 taskResultHandler 上,不挂回 Relay:
// 挂回 Relay 的话「走模块」就成了一句空话——谁都能 r.OnResult(...) 绕过 r.results()。
func TestTheResultHandlersMethodsAreNotRelayMethods(t *testing.T) {
	for name, src := range relaySources(t) {
		for _, m := range []string{"OnResult", "OnAck", "OnNack", "OnProgress", "owned", "owns", "rejectForeign"} {
			if strings.Contains(src, "func (r *Relay) "+m+"(") {
				t.Errorf("%s 把结果处理模块的 %s 挂回了 Relay——它应当是 taskResultHandler 的方法", name, m)
			}
		}
	}
}
