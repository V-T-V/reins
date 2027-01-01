package main

import (
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// idempotencyCache 缓存任务的幂等键：执行中的占着位，执行完的存结果——防 Relay 重投导致重复执行。
//
// 工作机制：
//   - 任务到达时认领（await）：已有结果 → 直接回放缓存结果（不重复执行）；正在执行 → 等它出结果再回放；
//     都没有 → 这一帧执行。
//   - 执行完把结果存进去（put）；panic 出来的失败不存、把位子让出来（abandon），重投的那份该有机会成功。
//   - cache 有 TTL（默认 1 小时）自动清理，防止无限增长；执行中的不过期。
//
// 幂等键优先用 task.IdempotencyKey，否则用 TaskID。
//
// P2-12 改进：TTL 从 10 分钟延长到 1 小时，覆盖 Relay reaper 周期（30s×N）
// 与大多数任务时长。内存缓存的局限：Agent 重启后失效——对此场景，Relay 侧的
// reaper 对 acknowledged 任务用 timeout×3 阈值（最小 300s），给足时间让长任务
// 完成，减少重启窗口期的重投。生产环境对非幂等任务（如"加用户"）应始终
// 携带显式 IdempotencyKey 并设计为幂等操作。
var idempotencyCache = &idemCache{
	ttl: 2 * time.Hour, // B2:覆盖更长断线窗口
}

type idemCache struct {
	mu  sync.Mutex
	ttl time.Duration
	m   map[string]idemEntry
}

type idemEntry struct {
	result   proto.TaskResult
	postedAt time.Time
	// done 非 nil = 这一条正在执行：出结果（或这一段执行被放弃）时关闭。关闭之前条目先在同一把锁下换掉，
	// 认领时拿到的 done 一定是还没关的。
	done chan struct{}
}

// keyFor 计算任务的幂等键。
func keyFor(task proto.TaskRequest) string {
	if task.IdempotencyKey != "" {
		return task.IdempotencyKey
	}
	return task.TaskID
}

// idemClaim 认领一个幂等键的结论。
type idemClaim int

const (
	idemExecute idemClaim = iota // 没有这一条（或已过期）：已经登记成「执行中」，由认领的那一帧执行
	idemReplay                   // 已有结果
	idemRunning                  // 正在执行：等它的 done 关闭之后再认领一次
)

// claim 认领一个幂等键：已完成的返回结果，执行中的返回它的 done，没有的登记成「执行中」。
func (c *idemCache) claim(key string) (idemClaim, proto.TaskResult, <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]idemEntry)
	}
	e, ok := c.m[key]
	if ok && e.done != nil {
		return idemRunning, proto.TaskResult{}, e.done
	}
	if ok && time.Since(e.postedAt) <= c.ttl {
		return idemReplay, e.result, nil
	}
	c.m[key] = idemEntry{postedAt: time.Now(), done: make(chan struct{})}
	return idemExecute, proto.TaskResult{}, nil
}

// await 认领一个幂等键，正在执行的等它（最多等到 giveUp 关闭）。waited = 中间等过正在执行的那一份。
// 回来的结论只有两种：回放 / 由调用方执行——等不到的也算「由调用方执行」：第一份超过任务时限还没结束
// （执行器不理会 ctx），后来的一份按修前的做法自己执行，不比修前差，也不假装挡得住不守时限的执行器。
func (c *idemCache) await(key string, giveUp <-chan struct{}) (idemClaim, proto.TaskResult, bool) {
	waited := false
	for {
		state, result, done := c.claim(key)
		if state != idemRunning {
			return state, result, waited
		}
		waited = true
		select {
		case <-done:
			continue // 那一份有结果了（或者位子让出来了）：再认领一次
		case <-giveUp:
			select {
			case <-done:
				continue
			default:
			}
			return idemExecute, proto.TaskResult{}, waited
		}
	}
}

// put 存入结果（执行完）。这一条正在执行时把位子让出来：等它的那些帧醒来再认领一次，拿到这里存的结果。
func (c *idemCache) put(key string, result proto.TaskResult) {
	c.mu.Lock()
	if c.m == nil {
		c.m = make(map[string]idemEntry)
	}
	done := c.m[key].done
	c.m[key] = idemEntry{result: result, postedAt: time.Now()}
	c.mu.Unlock()
	if done != nil {
		close(done)
	}
}

// abandon 这一段执行没有结果可存（panic 出来的失败不存）：位子让出来，等它的那些帧醒来再认领、轮到自己执行。
// 这一条已经被别的执行写上结果了就不动（那个执行有自己的结果）。
func (c *idemCache) abandon(key string) {
	c.mu.Lock()
	done := c.m[key].done
	if done != nil {
		delete(c.m, key)
	}
	c.mu.Unlock()
	if done != nil {
		close(done)
	}
}

// sweep 清理过期项（周期调用）。执行中的不过期——它执行完自己会换成结果或者让出位子。
func (c *idemCache) sweep() {
	c.mu.Lock()
	for k, e := range c.m {
		if e.done != nil {
			continue
		}
		if time.Since(e.postedAt) > c.ttl {
			delete(c.m, k)
		}
	}
	c.mu.Unlock()
}
