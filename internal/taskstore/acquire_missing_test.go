package taskstore

import (
	"testing"

	bolt "go.etcd.io/bbolt"
)

// TestAcquiringATaskThatIsNotStoredIsRefused 存储里没有这条任务时占坑:两个实现都报错、什么都不建。
//
// 「不在 store 就允许投递」原是给不经持久化的调用方留的——Relay 架构优化 PR 6 起开着持久化的投递先拒「不在存储里」的
// 任务,没有这样的调用方了;留着就是一扇旁路:谁绕过入口直接调投递,存储这一头会放行,投出去的任务没有记录。
// 同一段里钉住既有行为:写失败的回退对不存在的任务是「没改成 + 报错」。
func TestAcquiringATaskThatIsNotStoredIsRefused(t *testing.T) {
	eachStore(t, func(t *testing.T, s TaskStore, name string) {
		if err := s.CASDispatchToPending("ghost"); err == nil {
			t.Errorf("%s: 存储里没有的任务,占坑应报错", name)
		}
		if cur, _ := s.GetTask("ghost"); cur != nil {
			t.Errorf("%s: 占坑不该凭空建出记录:%+v", name, cur)
		}

		putTask(t, s, "gone", StatusPending, 0)
		if err := s.DeleteTask("gone"); err != nil {
			t.Fatalf("%s: 删任务: %v", name, err)
		}
		if err := s.CASDispatchToPending("gone"); err == nil {
			t.Errorf("%s: 删掉的任务再占坑同样应报错", name)
		}

		if done, err := s.RollbackDispatch("ghost"); done || err == nil {
			t.Errorf("%s: 不存在的任务回退应是「没改成 + 报错」,实际 done=%v err=%v", name, done, err)
		}

		// 记录读不出来(bbolt 桶里直接写一段坏 JSON;内存版存的是结构体、放不进坏记录):同样拒绝——
		// 此前返回 nil 等于放行,而记录没改成 dispatched,之后还会再投
		if st, ok := s.(*Store); ok {
			if err := st.db.Update(func(tx *bolt.Tx) error {
				return tx.Bucket([]byte(bucketTasks)).Put([]byte("bad"), []byte("{not json"))
			}); err != nil {
				t.Fatalf("%s: 写坏记录: %v", name, err)
			}
			if err := s.CASDispatchToPending("bad"); err == nil {
				t.Errorf("%s: 记录读不出来的任务,占坑应报错", name)
			}
		}
	})
}
