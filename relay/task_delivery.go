package main

// 投递一条任务(投递模块的 Deliver):租户中央闸、单帧上限、投递次数兜底、占坑(pending → dispatched)、
// 在途计数、写帧,以及帧没写出去时的回退。各条投递路径(直接下发 / 上线补投 / 被拒后的补投 /
// reaper 重投 / 批量重试 / DAG / cron)都经过这里——别的文件只调 taskDispatcher 的方法(task_dispatcher.go)。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/V-T-V/reins/proto"
)

// dispatchWritten 测试接缝:任务帧写进 WS 之后、收尾之前的通知点(nil = 什么都不做)。
// Agent 的回帧(ACK / NACK / result)可能比收尾先到;测试用它把收尾挡住,确定性地排出这个先后。
var dispatchWritten func(taskID string)

// dispatchWrite 测试接缝:替换「把任务帧写进 WS」这一步(nil = 真的写)。
// 测试用它确定性地模拟写失败——真把连接弄断的话,断开与补投谁先谁后要看调度。
var dispatchWrite func(conn *wsConn, ctx context.Context, env proto.Envelope) error

// Deliver 投递一条任务,返回这次调用是不是真的把它投出去了(false + nil = 别的路径刚好抢先
// 投了同一条任务——它在路上,不算失败;补投据此知道自己的凭据没花出去)。
//
// P0-C3 修复:投递前 CAS 占坑(CASDispatchToPending),只允许 pending→dispatched。
// 防止 reaper 的重投与上线补投并发向 Agent 发同一任务两次。
func (d taskDispatcher) Deliver(conn *wsConn, task proto.TaskRequest) (bool, error) {
	r := d.r
	// 信封先于一切构造:构造失败时任务还留在 pending,不占坑、不计在途
	env, err := proto.NewEnvelope(proto.TypeTaskRequest, "relay", task.AgentID, task)
	if err != nil {
		return false, err
	}
	existed := false // store 里本来就有这条任务(与「不经持久化的调用方」区分)
	if r.store != nil {
		existing, _ := r.store.GetTask(task.TaskID)
		existed = existing != nil
		if existed {
			// 2026 租户加固·中央闸:租户任务只经**同租户**连接投递。这是全部投递路径
			// (直接下发/离线补投/reaper 重投/batch 重试/DAG/cron)的唯一咽喉——
			// 即使某条路径的目标解析有疏漏,任务也出不了本租户。admin 域任务不受限。
			// 必须在 CAS 之前:被拒的投递不改任务状态(留在 pending)。
			// 判据在 taskPassesGate(task_dispatcher.go):补投挑任务用的是同一条。
			if !taskPassesGate(*existing, conn) {
				connTenant := ""
				if conn != nil {
					connTenant = conn.tenant
				}
				log.Printf("[tenant] 拒绝投递 task=%s: 任务归属租户 %q 与连接租户 %q 不符",
					task.TaskID, existing.Tenant, connTenant)
				return false, fmt.Errorf("任务 %s 归属租户与目标连接不符", task.TaskID)
			}
			// 单帧上限兜底(2026-12-27 第五轮第四十一批,见 tasksize.go):闸之前排进存储的超大任务在这里转 failed,
			// 不发帧——发出去 Agent 那头会断连接,没 ACK、reaper 回退重投、再断,直到投递次数用完。
			// 留 dispatchSlackBytes 的余量:入口只按类型 + 载荷量过,别把入口收下的任务在这里判成过大
			if len(env.Payload) > maxTaskPayloadBytes+dispatchSlackBytes {
				if tr, err := r.failOversizedTask(task, len(env.Payload)); err != nil {
					return false, fmt.Errorf("%w: %s(%d 字节),转 failed 没写成: %w", errTaskTooLarge, task.TaskID, len(env.Payload), err)
				} else if tr.Changed {
					return false, fmt.Errorf("%w: %s(%d 字节),已转 failed", errTaskTooLarge, task.TaskID, len(env.Payload))
				}
				// 没判成:任务已不在排队中(别的路径刚投出去 / 已终态)——不碰,交给下面的占坑按它当下的状态说
			}
			// E2/W1:maxAttempts 兜底,防 poison task 无限重投。
			// 判失败只认还在排队中的(lifecycle.FailPending):「次数用完」是投递之前读到的这一眼,判的时候别的路径
			// 可能刚把最后一次投递投出去(Agent 手上在跑)——按过时的读数判会把它改成失败、在途减掉、落一条假结果。
			// 没判成的不在这里下结论,同样交给下面的占坑(在路上的 = 已被别的路径投递,不算失败)。
			if existing.Attempt >= MaxTaskAttempts {
				tr, err := r.lifecycle().FailPending(existing, proto.TaskResult{
					TaskID: task.TaskID, Success: false,
					Error: fmt.Sprintf("达到最大投递次数 %d", MaxTaskAttempts),
				})
				if err != nil {
					log.Printf("[task] task=%s 达到最大投递次数 %d,转 failed 没写成: %v", task.TaskID, MaxTaskAttempts, err)
					return false, fmt.Errorf("任务 %s 超过最大投递次数(转 failed 没写成: %w)", task.TaskID, err)
				}
				if tr.Changed {
					log.Printf("[task] task=%s 达到最大投递次数 %d,转 failed", task.TaskID, MaxTaskAttempts)
					metrics.Inc("failed")
					if r.audit != nil {
						r.audit.Log(AuditEntry{Event: "task_max_attempts", TaskID: task.TaskID, Detail: fmt.Sprintf("超过 %d 次", MaxTaskAttempts)})
					}
					return false, fmt.Errorf("任务 %s 超过最大投递次数", task.TaskID)
				}
				log.Printf("[task] task=%s 次数已到 %d,但已不在排队中(状态 %s),不判失败", task.TaskID, MaxTaskAttempts, tr.From)
			}
		}
		// P0-C3:占坑——只允许 pending→dispatched,防止并发重复投递;在途 +1 在帧写出去**之前**
		// (Agent 拒收 / 回结果可以快到赶在写帧的收尾之前——先减后加的话,减的那一下被钳在 0)。
		// 已 dispatched/acknowledged/终态的任务跳过。两件事都在生命周期模块里做(task_lifecycle.go)。
		acquired, err := r.lifecycle().AcquireDispatch(existing, task)
		if err != nil {
			// 别的路径(空位补投 / reaper 重投 / 重连补投)刚好先把这条任务投出去了:它已经在路上,
			// 当作投递成功。报错的话 POST /api/tasks 会回 502「转发任务失败」——任务其实在跑。
			// 终态(已取消 / 已失败)的仍然报错。
			if errors.Is(err, errTaskAlreadyDispatched) {
				log.Printf("[task] task=%s 已被别的路径投递(状态 %s),不重复下发", task.TaskID, acquired.From)
				return false, nil
			}
			log.Printf("[task] task=%s 已被并发投递或终态,跳过: %v", task.TaskID, err)
			return false, err
		}
		r.applyInFlight(acquired)
	}
	// 不经持久化的超大任务(没地方记失败):同样不发帧
	if len(env.Payload) > maxTaskPayloadBytes+dispatchSlackBytes {
		return false, fmt.Errorf("%w: %s(%d 字节)", errTaskTooLarge, task.TaskID, len(env.Payload))
	}

	// 用独立 ctx(不绑请求生命周期,因 Agent 可能慢)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var werr error
	if dispatchWrite != nil {
		werr = dispatchWrite(conn, ctx, env)
	} else {
		werr = conn.writeJSON(ctx, env)
	}
	if werr != nil {
		// WS 写失败:这次投递不算。回退与在途都按生命周期模块的结果来——只回退还在 dispatched 的任务;
		// 帧其实到了、Agent 已经 ACK / 回了结果的,不拖回 pending、在途也不动。
		// 错误带着「没写出去」的标记——补投据此停下等重连;别的失败(这一条任务过不了这条连接)是跳过去看下一个
		d.undoDispatch(task)
		return false, fmt.Errorf("%w: %w", errTaskNotWritten, werr)
	}
	if dispatchWritten != nil {
		dispatchWritten(task.TaskID)
	}
	// 更新持久化状态
	if r.store != nil {
		cur, _ := r.store.GetTask(task.TaskID)
		if cur == nil && !existed {
			// 条目一直不存在(不经持久化的调用方):建一条
			now := time.Now().UnixMilli()
			cur = &StoredTask{Request: task, Status: StatusDispatched, Attempt: 1, CreatedAt: now, UpdatedAt: now}
			_ = r.store.SaveTask(*cur)
		}
		// 条目本来就有的时候这里**不回写**:CAS 已经一步记好了状态 / 次数 / 时间。曾经还会再存一份
		// dispatched 快照——Attempt 被记两次(MaxTaskAttempts=5 实际只允许投 3 次),夹在写帧与回写之间
		// 到达的 ACK / NACK / result 还会被盖回 dispatched(任务被执行第二次、被拒的任务要等 reaper 超时才重投)。
		metrics.Inc("dispatched")
		if cur == nil {
			log.Printf("[task] 下发 task=%s type=%s → agent=%s", task.TaskID, task.Type, task.AgentID)
		} else {
			log.Printf("[task] 下发 task=%s type=%s → agent=%s (attempt=%d)", task.TaskID, task.Type, task.AgentID, cur.Attempt)
		}
	} else {
		log.Printf("[task] 下发 task=%s type=%s → agent=%s", task.TaskID, task.Type, task.AgentID)
	}
	return true, nil
}

// agentSupports 检查 Agent 是否支持任务类型(S3 能力感知路由)。
func (r *Relay) agentSupports(agentID, taskType string) bool {
	return r.agents.Supports(agentID, taskType)
}

// agentCapabilities 返回 Agent 能力列表。
func (r *Relay) agentCapabilities(agentID string) []string {
	return r.agents.Capabilities(agentID)
}

// undoDispatch 帧没写出去:这次投递不算。回退与在途都按生命周期模块的结果来——只回退还在 dispatched 的任务
// (在途是在写帧之前加的,跟着减回去);任务已被 Agent 认领 / 已出结果 / 已被别的路径回退的什么都不动。
func (d taskDispatcher) undoDispatch(task proto.TaskRequest) {
	d.r.applyInFlight(d.r.lifecycle().RollbackDispatch(task))
}

// errTaskNotWritten 任务帧没写出去(连接不行了)。补投据此区分两种失败:这种该停下等重连
// (后面的同样写不出去),别的(这一条任务过不了这条连接)该跳过去看下一个。
var errTaskNotWritten = errors.New("任务帧没写出去")
