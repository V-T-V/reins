package main

// 投递模块的边界守卫(2026-12-31 Relay 架构优化 PR 4):任务帧只从投递模块写出去,投递的各条路径只在投递模块里编排。
// 方案要求「Dispatcher 独占投递」——别的文件(提交入口 / 批量 / DAG / cron / 脚本库 / 流式 / 自更新 / reaper /
// Agent 连入 / 回流帧的处理)一律走 r.dispatcher() 的方法,不直接碰投递原语,也不自己往连接里写任务帧。
// 这两条读的是源文件:改了接线、多出一条绕过模块的路,这里先红。

import (
	"os"
	"strings"
	"testing"
)

// dispatcherFiles 投递模块的文件:投递原语(task_delivery.go)与各条投递路径的编排(task_dispatcher.go)。
var dispatcherFiles = map[string]bool{"task_dispatcher.go": true, "task_delivery.go": true}

// relaySources 本包非测试的 .go 源文件:文件名 → 去掉注释行之后的内容(注释里提到这些名字不算调用)。
func relaySources(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读包目录: %v", err)
	}
	out := map[string]string{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("读 %s: %v", name, err)
		}
		var kept []string
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			kept = append(kept, line)
		}
		out[name] = strings.Join(kept, "\n")
	}
	if len(out) < 20 {
		t.Fatalf("只读到 %d 个源文件,包目录不对?", len(out))
	}
	return out
}

// TestOnlyTheDispatcherWritesTaskFrames 任务帧(proto.TypeTaskRequest 的信封)只在投递模块里构造,
// 「把帧写进连接」的两个测试接缝(dispatchWrite / dispatchWritten)也只归它。
func TestOnlyTheDispatcherWritesTaskFrames(t *testing.T) {
	for name, src := range relaySources(t) {
		if dispatcherFiles[name] {
			continue
		}
		for _, token := range []string{"proto.TypeTaskRequest", "dispatchWrite", "dispatchWritten"} {
			if strings.Contains(src, token) {
				t.Errorf("%s 自己构造 / 写出任务帧(%s)——投递只能走投递模块(r.dispatcher().Deliver)", name, token)
			}
		}
	}
}

// TestEveryPathDeliversThroughTheDispatcherModule 投递原语与补投的各条路径只在投递模块里被调用:
// Deliver / undoDispatch / pendingTasksFor(投递一条、挑任务)只在模块的两个文件里出现;
// 修前的名字(deliverTask / dispatchTask / pumpPending / pumpIfRefused / retryPending / dispatchPendingTasks /
// tryRedispatch)也不许在别处复活。别的文件走模块的方法(r.dispatcher().Deliver / OnConnect / Pump / SlotFreed / Refused …)。
func TestEveryPathDeliversThroughTheDispatcherModule(t *testing.T) {
	primitives := []string{
		"deliverTask(", "dispatchTask(", "pumpPending(", "pumpIfRefused(", "retryPending(", "dispatchPendingTasks(", "tryRedispatch(",
		"undoDispatch(", "pendingTasksFor(",
	}
	for name, src := range relaySources(t) {
		if dispatcherFiles[name] {
			continue
		}
		for _, call := range primitives {
			if strings.Contains(src, call) {
				t.Errorf("%s 直接调用 %s —— 投递的入口与补投路径归投递模块,别处走 r.dispatcher() 的方法", name, call)
			}
		}
	}
}

// TestTheDispatchersMethodsAreNotRelayMethods 投递模块的方法挂在 taskDispatcher 上,不挂回 Relay:
// 挂回 Relay 的话「走模块」就成了一句空话——谁都能 r.Deliver(...) 绕过 r.dispatcher()。
func TestTheDispatchersMethodsAreNotRelayMethods(t *testing.T) {
	for name, src := range relaySources(t) {
		for _, m := range []string{"Deliver", "OnConnect", "Pump", "PumpIfRefused", "Probe", "Refused", "SlotFreed", "Redispatch"} {
			if strings.Contains(src, "func (r *Relay) "+m+"(") {
				t.Errorf("%s 把投递模块的 %s 挂回了 Relay——它应当是 taskDispatcher 的方法", name, m)
			}
		}
	}
}
