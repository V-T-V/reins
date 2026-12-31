package taskstore

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// 结果提交 / 取消 / 认领三个原子操作(2026-12-30 Relay 架构优化 PR 3)+ 判排队中的任务失败(2026-12-31 PR 4):
// 只认 TaskStore 接口,bbolt 与内存两个实现各跑一遍。

// commitOf 读一次结果提交的三个返回值,拼成一句话(报错的文案两个实现不一定一样,只分「有没有」)。
func commitOf(t *testing.T, s TaskStore, taskID string, res proto.TaskResult, status string) string {
	t.Helper()
	out, err := s.RecordResult(taskID, res, status)
	e := "nil"
	if err != nil {
		e = "err"
	}
	return out.Prev + ":" + strconv.FormatBool(out.Changed) + ":" + strconv.FormatBool(out.ResultSaved) + ":" + e
}

func prevOf(prev string, changed bool, err error) string {
	e := "nil"
	if err != nil {
		e = "err"
	}
	return prev + ":" + strconv.FormatBool(changed) + ":" + e
}

// failOf 读一次「判排队中的任务失败」的返回值,拼成一句话(转换前的状态:改没改:结果存没存:有没有报错)。
func failOf(t *testing.T, s TaskStore, taskID string) string {
	t.Helper()
	out, err := s.FailPending(taskID, proto.TaskResult{TaskID: taskID, Success: false, Error: "e"})
	e := "nil"
	if err != nil {
		e = "err"
	}
	return out.Prev + ":" + strconv.FormatBool(out.Changed) + ":" + strconv.FormatBool(out.ResultSaved) + ":" + e
}

// TestRecordResultCommitsResultAndStatusTogether 在途任务的结果提交:结果与状态一起落下;已在终态的任务
// 第二个结果不覆盖、状态不动;取消之后才到的第一个结果留得住输出;入参不对 / 任务不存在什么都不改。
func TestRecordResultCommitsResultAndStatusTogether(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		putTask(t, s, "c1", StatusDispatched, 1)
		if got := commitOf(t, s, "c1", proto.TaskResult{TaskID: "c1", Success: true, Stdout: "FIRST"}, StatusCompleted); got != "dispatched:true:true:nil" {
			t.Fatalf("%s: 在途任务的结果提交(转换前的状态:改没改:结果存没存:报错)应为 dispatched:true:true:nil,实际 %s", name, got)
		}
		if st, attempt, _ := stateOf(t, s, "c1"); st != StatusCompleted || attempt != 1 {
			t.Errorf("%s: 提交之后应是 completed、次数不变:实际 %s / %d 次", name, st, attempt)
		}
		if res, _ := s.GetResult("c1"); res == nil || res.Stdout != "FIRST" {
			t.Errorf("%s: 结果应落下去:实际 %+v", name, res)
		}
		if done, _ := s.ListTasksByStatus(StatusCompleted); len(done) != 1 || done[0].Request.TaskID != "c1" {
			t.Errorf("%s: 状态索引里 completed 应有它:实际 %+v", name, done)
		}
		if left, _ := s.ListTasksByStatus(StatusDispatched); len(left) != 0 {
			t.Errorf("%s: 状态索引里 dispatched 不该还有它:实际 %+v", name, left)
		}

		// 第二个结果:不覆盖、状态不动
		if got := commitOf(t, s, "c1", proto.TaskResult{TaskID: "c1", Success: true, Stdout: "SECOND"}, StatusCompleted); got != "completed:false:false:nil" {
			t.Errorf("%s: 已在终态、已有结果:应什么都不改(completed:false:false:nil),实际 %s", name, got)
		}
		if res, _ := s.GetResult("c1"); res == nil || res.Stdout != "FIRST" {
			t.Errorf("%s: 第二个结果不该覆盖第一个:实际 %+v", name, res)
		}

		// 取消之后才到的结果:输出留得住,状态不动
		putTask(t, s, "c2", StatusAcknowledged, 1)
		if _, _, err := s.CancelTask("c2"); err != nil {
			t.Fatalf("%s: 取消 c2: %v", name, err)
		}
		if got := commitOf(t, s, "c2", proto.TaskResult{TaskID: "c2", Success: false, Error: "stopped"}, StatusFailed); got != "cancelled:false:true:nil" {
			t.Errorf("%s: 已取消的任务收到第一个结果:应只落结果(cancelled:false:true:nil),实际 %s", name, got)
		}
		if st, _, _ := stateOf(t, s, "c2"); st != StatusCancelled {
			t.Errorf("%s: 已取消的任务不该被结果改成别的:实际 %s", name, st)
		}
		if res, _ := s.GetResult("c2"); res == nil || res.Error != "stopped" {
			t.Errorf("%s: 取消之后到的输出应留得住:实际 %+v", name, res)
		}

		// 失败的结果;目标状态不是终态 / 任务不存在:报错、什么都不改
		putTask(t, s, "c3", StatusAcknowledged, 2)
		if got := commitOf(t, s, "c3", proto.TaskResult{TaskID: "c3", Success: false}, StatusFailed); got != "acknowledged:true:true:nil" {
			t.Errorf("%s: 失败的结果:应 acknowledged:true:true:nil,实际 %s", name, got)
		}
		if out, err := s.RecordResult("c3", proto.TaskResult{TaskID: "c3"}, StatusPending); err == nil || out.Changed {
			t.Errorf("%s: 目标状态不是终态应报错:实际 %+v / %v", name, out, err)
		}
		if out, err := s.RecordResult("nope", proto.TaskResult{TaskID: "nope"}, StatusCompleted); err == nil || out.Changed {
			t.Errorf("%s: 任务不存在应报错:实际 %+v / %v", name, out, err)
		}
		if got, _ := s.GetTask("nope"); got != nil {
			t.Errorf("%s: 不该把不存在的任务建出来:%+v", name, got)
		}
		if res, _ := s.GetResult("nope"); res != nil {
			t.Errorf("%s: 不该给不存在的任务落结果:%+v", name, res)
		}
	})
}

// TestCancelTaskCancelsAnythingThatIsNotTerminal 原子取消:排队中 / 已投递 / 已认领的都作废,返回转换前的状态;
// 已在终态的不动。
func TestCancelTaskCancelsAnythingThatIsNotTerminal(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		putTask(t, s, "k1", StatusPending, 0)
		k2 := putTask(t, s, "k2", StatusDispatched, 1)
		putTask(t, s, "k3", StatusAcknowledged, 1)
		putTask(t, s, "k4", StatusCompleted, 1)
		putTask(t, s, "k5", StatusCancelled, 1)
		want := map[string]string{
			"k1": "pending:true:nil", "k2": "dispatched:true:nil", "k3": "acknowledged:true:nil",
			"k4": "completed:false:nil", "k5": "cancelled:false:nil",
		}
		for _, id := range []string{"k1", "k2", "k3", "k4", "k5"} {
			if got := prevOf(s.CancelTask(id)); got != want[id] {
				t.Errorf("%s: 取消 %s(转换前的状态:改没改:报错)应为 %s,实际 %s", name, id, want[id], got)
			}
		}
		for id, st := range map[string]string{"k1": StatusCancelled, "k2": StatusCancelled, "k3": StatusCancelled, "k4": StatusCompleted, "k5": StatusCancelled} {
			if got, _, _ := stateOf(t, s, id); got != st {
				t.Errorf("%s: 取消之后 %s 应是 %s:实际 %s", name, id, st, got)
			}
		}
		// 状态索引跟着改:cancelled 里有它们,原来那几个状态里不再有
		if got, _ := s.ListTasksByStatus(StatusCancelled); len(got) != 4 {
			t.Errorf("%s: 状态索引里 cancelled 应有 4 条:实际 %d", name, len(got))
		}
		for _, st := range []string{StatusPending, StatusDispatched, StatusAcknowledged} {
			if got, _ := s.ListTasksByStatus(st); len(got) != 0 {
				t.Errorf("%s: 取消之后状态索引里 %s 不该还有它们:实际 %+v", name, st, got)
			}
		}
		// 更新时间与另两条取消路径同口径:不刷新
		if _, _, got := stateOf(t, s, "k2"); got != k2.UpdatedAt {
			t.Errorf("%s: 取消不该刷新更新时间:%d(原 %d)", name, got, k2.UpdatedAt)
		}
		if prev, changed, err := s.CancelTask("nope"); err == nil || changed || prev != "" {
			t.Errorf("%s: 取消不存在的任务应报错:实际 %q / %v / %v", name, prev, changed, err)
		}
	})
}

// TestFailPendingOnlyFailsWhatIsStillQueued Relay 自己判失败(投递前的兜底):只有排队中的任务转 failed 并落结果;
// 在路上的(dispatched / acknowledged——别的路径刚把它投出去,Agent 手上在跑)与已终态的都不动、结果也不落。
// 修前没有这个操作,投递按之前读到的那一眼直接走 RecordResult,在路上的任务一并被判成失败。
func TestFailPendingOnlyFailsWhatIsStillQueued(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		f1 := putTask(t, s, "f1", StatusPending, 5)
		putTask(t, s, "f2", StatusDispatched, 5)
		putTask(t, s, "f3", StatusAcknowledged, 3)
		putTask(t, s, "f4", StatusCompleted, 1)
		putTask(t, s, "f5", StatusCancelled, 1)
		want := map[string]string{
			"f1": "pending:true:true:nil", "f2": "dispatched:false:false:nil", "f3": "acknowledged:false:false:nil",
			"f4": "completed:false:false:nil", "f5": "cancelled:false:false:nil",
		}
		for _, id := range []string{"f1", "f2", "f3", "f4", "f5"} {
			out, err := s.FailPending(id, proto.TaskResult{TaskID: id, Success: false, Error: "达到最大投递次数"})
			e := "nil"
			if err != nil {
				e = "err"
			}
			if got := out.Prev + ":" + strconv.FormatBool(out.Changed) + ":" + strconv.FormatBool(out.ResultSaved) + ":" + e; got != want[id] {
				t.Errorf("%s: 判失败 %s(转换前的状态:改没改:结果存没存:报错)应为 %s,实际 %s", name, id, want[id], got)
			}
		}
		for id, st := range map[string]string{"f1": StatusFailed, "f2": StatusDispatched, "f3": StatusAcknowledged, "f4": StatusCompleted, "f5": StatusCancelled} {
			if got, _, _ := stateOf(t, s, id); got != st {
				t.Errorf("%s: 判失败之后 %s 应是 %s:实际 %s", name, id, st, got)
			}
		}
		// 结果:只有真被判失败的那一条有
		if res, _ := s.GetResult("f1"); res == nil || res.Error != "达到最大投递次数" {
			t.Errorf("%s: 排队中的任务被判失败应落结果:实际 %+v", name, res)
		}
		for _, id := range []string{"f2", "f3", "f4", "f5"} {
			if res, _ := s.GetResult(id); res != nil {
				t.Errorf("%s: %s 没被判失败,不该有结果:实际 %+v", name, id, res)
			}
		}
		if _, attempt, updated := stateOf(t, s, "f1"); attempt != 5 || updated != f1.UpdatedAt {
			t.Errorf("%s: 判失败不动次数(%d,应 5)、不刷新更新时间(%d,原 %d)", name, attempt, updated, f1.UpdatedAt)
		}
		if got, _ := s.ListTasksByStatus(StatusFailed); len(got) != 1 || got[0].Request.TaskID != "f1" {
			t.Errorf("%s: 状态索引里 failed 应只有 f1:实际 %+v", name, got)
		}
		if left, _ := s.ListTasksByStatus(StatusPending); len(left) != 0 {
			t.Errorf("%s: 状态索引里 pending 不该还有它:实际 %+v", name, left)
		}
		if out, err := s.FailPending("nope", proto.TaskResult{TaskID: "nope"}); err == nil || out.Changed || out.Prev != "" {
			t.Errorf("%s: 判失败不存在的任务应报错:实际 %+v / %v", name, out, err)
		}
	})
}

// TestMarkAcknowledgedReportsThePreviousStatus 原子认领:返回转换前的状态——dispatched 是平常的认领,
// pending 是「帧其实到了、投递却被回退了」的迟到 ACK;已认领的不动;终态报错。
func TestMarkAcknowledgedReportsThePreviousStatus(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		putTask(t, s, "a1", StatusDispatched, 1)
		if got := prevOf(s.MarkAcknowledged("a1")); got != "dispatched:true:nil" {
			t.Errorf("%s: 认领 dispatched 的任务应为 dispatched:true:nil,实际 %s", name, got)
		}
		if got := prevOf(s.MarkAcknowledged("a1")); got != "acknowledged:false:nil" {
			t.Errorf("%s: 重复的认领应什么都不改(acknowledged:false:nil),实际 %s", name, got)
		}
		if st, _, _ := stateOf(t, s, "a1"); st != StatusAcknowledged {
			t.Errorf("%s: 认领之后应是 acknowledged:实际 %s", name, st)
		}
		// 状态索引跟着改
		if got, _ := s.ListTasksByStatus(StatusAcknowledged); len(got) != 1 || got[0].Request.TaskID != "a1" {
			t.Errorf("%s: 状态索引里 acknowledged 应只有 a1:实际 %+v", name, got)
		}
		if got, _ := s.ListTasksByStatus(StatusDispatched); len(got) != 0 {
			t.Errorf("%s: 状态索引里 dispatched 不该还有 a1:实际 %+v", name, got)
		}
		putTask(t, s, "a2", StatusPending, 1)
		if got := prevOf(s.MarkAcknowledged("a2")); got != "pending:true:nil" {
			t.Errorf("%s: 迟到的认领应成并报出转换前是 pending,实际 %s", name, got)
		}
		putTask(t, s, "a3", StatusCompleted, 1)
		if got := prevOf(s.MarkAcknowledged("a3")); got != "completed:false:err" {
			t.Errorf("%s: 终态不该被认领改回(completed:false:err),实际 %s", name, got)
		}
		if st, _, _ := stateOf(t, s, "a3"); st != StatusCompleted {
			t.Errorf("%s: 终态任务被认领改动了:%s", name, st)
		}
		if got := prevOf(s.MarkAcknowledged("nope")); got != ":false:err" {
			t.Errorf("%s: 认领不存在的任务应报错,实际 %s", name, got)
		}
	})
}

// TestBothStoresCommitTheSameWay 同一串操作,两个实现每一步的结果(转换前的状态 / 改没改 / 结果存没存 / 有没有报错)必须一样。
func TestBothStoresCommitTheSameWay(t *testing.T) {
	run := func(t *testing.T, s TaskStore) []string {
		log := make([]string, 0, 18) // 下面正好 18 步
		put := func(id, status string, attempt int) {
			putTask(t, s, id, status, attempt)
		}
		put("t", StatusPending, 0)
		log = append(log, "cancel-pending:"+prevOf(s.CancelTask("t")))
		put("t", StatusDispatched, 1)
		log = append(log, "ack:"+prevOf(s.MarkAcknowledged("t")))
		log = append(log, "ack-again:"+prevOf(s.MarkAcknowledged("t")))
		log = append(log, "result:"+commitOf(t, s, "t", proto.TaskResult{TaskID: "t", Success: true, Stdout: "one"}, StatusCompleted))
		log = append(log, "result-again:"+commitOf(t, s, "t", proto.TaskResult{TaskID: "t", Success: true, Stdout: "two"}, StatusCompleted))
		log = append(log, "ack-terminal:"+prevOf(s.MarkAcknowledged("t")))
		log = append(log, "cancel-terminal:"+prevOf(s.CancelTask("t")))
		put("u", StatusDispatched, 1)
		log = append(log, "cancel-inflight:"+prevOf(s.CancelTask("u")))
		log = append(log, "result-after-cancel:"+commitOf(t, s, "u", proto.TaskResult{TaskID: "u", Success: false, Error: "x"}, StatusFailed))
		log = append(log, "result-after-cancel-again:"+commitOf(t, s, "u", proto.TaskResult{TaskID: "u", Success: false, Error: "y"}, StatusFailed))
		put("v", StatusDispatched, 1)
		log = append(log, "rollback-then-ack:rollback:"+prev2(s.RollbackDispatch("v")))
		log = append(log, "rollback-then-ack:ack:"+prevOf(s.MarkAcknowledged("v")))
		log = append(log, "fail:"+commitOf(t, s, "v", proto.TaskResult{TaskID: "v", Success: false, Error: "z"}, StatusFailed))
		put("w", StatusPending, 5)
		log = append(log, "fail-pending:"+failOf(t, s, "w"))
		log = append(log, "fail-pending-again:"+failOf(t, s, "w")) // 已 failed:不动
		put("x", StatusDispatched, 5)
		log = append(log, "fail-pending-inflight:"+failOf(t, s, "x")) // 在路上:不动、结果不落
		res, _ := s.GetResult("t")
		log = append(log, "stored:"+res.Stdout)
		if r, _ := s.GetResult("x"); r == nil {
			log = append(log, "inflight-result:none")
		} else {
			log = append(log, "inflight-result:"+r.Error)
		}
		return log
	}
	s, err := OpenStore(filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatalf("打开 bbolt: %v", err)
	}
	defer s.Close()
	boltLog, memLog := run(t, s), run(t, NewMemoryStore())
	if len(boltLog) != 18 || len(memLog) != 18 {
		t.Fatalf("步骤数不对: bbolt %d / memory %d(应 18)", len(boltLog), len(memLog))
	}
	for i := range boltLog {
		if boltLog[i] != memLog[i] {
			t.Fatalf("第 %d 步两个实现不一致:\n  bbolt   %s\n  memory  %s", i+1, boltLog[i], memLog[i])
		}
	}
}

// prev2 把「改没改 + 报错」拼成一句话。
func prev2(done bool, err error) string {
	e := "nil"
	if err != nil {
		e = "err"
	}
	return strconv.FormatBool(done) + ":" + e
}
