package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/V-T-V/reins/proto"
)

// maxTaskPayloadBytes 任务体(序列化后的 TaskRequest)的上限。
//
// Relay → Agent 的控制帧在 Agent 那头有读上限(32 MiB,见 agent/connection.go 的 SetReadLimit):超了 Agent 会断开
// 这条连接——这条任务没人执行(dispatched 没有 ACK,reaper 回退重投,再断一次,直到投递次数用完),同一时刻这个 Agent
// 上在途的任务、交互式终端、隧道都跟着断。所以所有会产生任务的入口在落盘 / 排队之前就拒掉(413),投递这一步再兜
// 一次底(闸之前排进存储的超大任务直接转 failed,不去断 Agent 的连接)。
//
// 2026-12-27 第五轮第四十一批。反方向(结果帧)见 agent/resultlimit.go 与 executors/capped.go。
const maxTaskPayloadBytes = 16 << 20

// cronBodyLimit 定时规则请求体(连载荷一起)的上限。比任务体上限小得多:规则每次到点都原样派生一条任务,
// 载荷里塞不了大东西——大脚本走文件传输落到 Agent 上,规则里只留一行命令。
const cronBodyLimit = 1 << 20

// dispatchSlackBytes 投递兜底的余量。批量 / 编排 / 定时规则 / 脚本库运行这些入口只按「类型 + 载荷」量大小,真投递时
// 任务还带着 task_id / agent_id / timeout(一两百字节):兜底要是也卡在同一个数上,贴着上限交上来的任务会「入口收了、
// 投递时又判过大」。兜底拦的是绕过入口闸的东西(旧 Relay 留下的、直接写进存储的),差一两百字节的无所谓。
const dispatchSlackBytes = 4096

// errTaskTooLarge 投递时发现任务体超过上限。
var errTaskTooLarge = errors.New("任务体超过单帧上限")

// taskTerminal 任务已是终态(完成了 / 失败了 / 取消了)。
func taskTerminal(status string) bool {
	return status == StatusCompleted || status == StatusFailed || status == StatusCancelled
}

// taskTooLarge 任务体序列化后是否超过上限,返回大小。序列化失败的按「没超」处理——让后面的路径照常报错。
// 口径与 proto.NewEnvelope 里 json.Marshal(task) 相同;批量 / 编排 / 定时规则这些入口只给 type + payload,
// 借同一个结构体量(真投递时多出来的 task_id / agent_id 只有几十字节,上限留得起)。
func taskTooLarge(task proto.TaskRequest) (int, bool) {
	b, err := json.Marshal(task)
	if err != nil {
		return 0, false
	}
	return len(b), len(b) > maxTaskPayloadBytes
}

// payloadTooLarge 按任务类型 + 载荷量(批量 / 编排 / 定时规则 / 脚本库运行用)。
func payloadTooLarge(taskType string, payload json.RawMessage) (int, bool) {
	return taskTooLarge(proto.TaskRequest{Type: taskType, Payload: payload})
}

// rejectOversizedPayload 超大的载荷:413 + 审计。what 说明是哪个入口(进日志),task 的 ID / Agent 可以为空。
func (r *Relay) rejectOversizedPayload(w http.ResponseWriter, id Identity, task proto.TaskRequest, size int, what string) {
	log.Printf("[task] 拒绝超大载荷(%s) task=%s type=%s agent=%s: %d 字节 > 上限 %d 字节",
		what, task.TaskID, task.Type, task.AgentID, size, maxTaskPayloadBytes)
	metrics.Inc("blocked")
	if r.audit != nil {
		r.audit.Log(AuditEntry{
			Event: "task_oversized", AgentID: task.AgentID, TaskID: task.TaskID, Type: task.Type,
			Operator: id.auditLabel(),
			Detail:   fmt.Sprintf("%s:%d 字节,上限 %d MiB", what, size, maxTaskPayloadBytes>>20),
			Tenant:   id.Tenant,
		})
	}
	writeJSON(w, http.StatusRequestEntityTooLarge, errMap(fmt.Errorf("任务体过大:%d 字节,上限 %d MiB(大脚本 / 大文件请走文件传输,落到 Agent 上再执行)",
		size, maxTaskPayloadBytes>>20)))
}

// failOversizedTask 投递这一步兜底:超大的任务不发帧,直接转 failed 并写明原因(任务不在存储里就什么都不做)。
// 只判还在排队中的(lifecycle.FailPending):别的路径刚把它投出去的、已终态的都不碰——指标 / 审计 / 日志也只记真判了的。
// 没判成时 Changed=false,由调用方按任务当下的状态继续说(在路上的 = 已被别的路径投递)。
func (r *Relay) failOversizedTask(task proto.TaskRequest, size int) (Transition, error) {
	if r.store == nil {
		return Transition{TaskID: task.TaskID, AgentID: task.AgentID}, nil
	}
	cur, _ := r.store.GetTask(task.TaskID) // 转换接着用这份记录,不再读
	if cur == nil {
		return Transition{TaskID: task.TaskID, AgentID: task.AgentID}, fmt.Errorf("任务 %s 不在存储里", task.TaskID)
	}
	tr, err := r.lifecycle().FailPending(cur, proto.TaskResult{
		TaskID: task.TaskID, Success: false,
		Error: fmt.Sprintf("任务体过大(%d 字节),上限 %d MiB:没有投递——这一帧发出去 Agent 会断开连接", size, maxTaskPayloadBytes>>20),
	})
	if err != nil || !tr.Changed {
		return tr, err
	}
	r.applyInFlight(tr)
	metrics.Inc("failed")
	log.Printf("[task] task=%s 任务体 %d 字节超过上限,转 failed(没有投递)", task.TaskID, size)
	if r.audit != nil {
		r.audit.Log(AuditEntry{
			Event: "task_oversized", AgentID: task.AgentID, TaskID: task.TaskID, Type: task.Type,
			Detail: fmt.Sprintf("投递前兜底:%d 字节,上限 %d MiB", size, maxTaskPayloadBytes>>20),
		})
	}
	return tr, nil
}
