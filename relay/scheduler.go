package main

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/V-T-V/reins/proto"
)

// CronRule/bucketCrons 已拆入 internal/taskstore;本包经 store_alias.go 引用。

// Scheduler 定时任务调度器。
//
// 用 robfig/cron/v3 做调度引擎，规则持久化到 bbolt。
// 到点时生成 TaskRequest 经 dispatchTask 投递（复用现有任务链路）。
type Scheduler struct {
	mu       sync.Mutex
	store    *Store
	relay    *Relay
	cron     *cron.Cron
	entryMap map[string]cron.EntryID // ruleID → cron entry
}

// NewScheduler 构造调度器。
func NewScheduler(store *Store, relay *Relay) *Scheduler {
	s := &Scheduler{
		store:    store,
		relay:    relay,
		entryMap: make(map[string]cron.EntryID),
	}
	return s
}

// Start 启动调度器，加载持久化规则。
func (s *Scheduler) Start() error {
	s.cron = cron.New()
	s.cron.Start()

	// 加载持久化规则
	rules := s.loadRules()
	for _, rule := range rules {
		if rule.Enabled {
			s.schedule(rule)
		}
	}
	log.Printf("[scheduler] 启动，已加载 %d 条规则", len(rules))
	return nil
}

// Stop 停止调度器。
func (s *Scheduler) Stop() {
	if s.cron != nil {
		s.cron.Stop()
	}
}

// errCronRuleExists 规则 ID 已存在(HTTP 层映射成 409)。
var errCronRuleExists = errors.New("规则 ID 已存在")

// beforeCronRuleSaved 在新建规则拿锁之前调用(测试里把并发的两个提交卡在「都要建」之后;生产里是 nil)。
var beforeCronRuleSaved func(ruleID string)

// AddRule 新增定时规则并持久化 + 调度。ID 已存在一律拒绝(要改规则请先删除再建)。
//
// 2026-12-17 复查修掉三处:
//   - 此前先写 CreatedAt=now,再拿「CreatedAt == 0」判断是不是新规则——判断永远不成立,
//     不带 enabled 的规则(CLI 的 cron add 就不带)落库即禁用、永不触发;
//   - ID 重复不查、按 ID 直接覆盖:别的租户用同一个 ID 提交就替换掉人家的定时任务,
//     而且旧 cron 条目不摘、新的再加一条,同一规则每次到点触发两遍;
//   - cron 表达式非法时规则照样落库并返回成功,只是永不触发(错误只进日志)。
//
// 2026-12-22:查重与落盘并进同一个写事务(CreateCronRule)、整个过程持锁——此前「先查再存」不在锁里、
// 落盘是无条件覆盖,并发的同 ID 提交全部过查重、后写的把先写的覆盖掉,而且两条都登记进 cron 引擎。
//
// CreatedAt<0 是「创建为禁用」的标记(CLI --disabled / REST 显式 enabled:false);
// 其余新规则默认启用。
func (s *Scheduler) AddRule(rule CronRule) error {
	if rule.ID == "" {
		return fmt.Errorf("规则 ID 不能为空")
	}
	if rule.CronExpr == "" {
		return fmt.Errorf("cron 表达式不能为空")
	}
	if _, err := cron.ParseStandard(rule.CronExpr); err != nil {
		return fmt.Errorf("cron 表达式无效: %w", err)
	}
	if beforeCronRuleSaved != nil {
		beforeCronRuleSaved(rule.ID)
	}
	rule.Enabled = rule.CreatedAt >= 0
	rule.CreatedAt = time.Now().UnixMilli()

	// 查重与落盘在同一个写事务里(ID 已存在就报 errCronRuleExists);锁住调度器是为了 cron 条目与 entryMap
	// 的登记不与别的 AddRule / RemoveRule 交错。
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.createRule(rule); err != nil {
		if errors.Is(err, ErrCronRuleExists) {
			return fmt.Errorf("%w: %s", errCronRuleExists, rule.ID)
		}
		return fmt.Errorf("持久化失败: %w", err)
	}
	s.schedule(rule)
	log.Printf("[scheduler] 新增规则 %s: %s → agent=%s type=%s enabled=%v",
		rule.ID, rule.CronExpr, rule.AgentID, rule.TaskType, rule.Enabled)
	return nil
}

// createRule 新建规则:落盘是「不存在才建」。没有 store(不持久化)时无从查重,规则只登记在内存里。
func (s *Scheduler) createRule(rule CronRule) error {
	if s.store == nil {
		return nil
	}
	return s.store.CreateCronRule(rule)
}

// RemoveRule 删除规则。
func (s *Scheduler) RemoveRule(ruleID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 从 cron 引擎移除
	if entryID, ok := s.entryMap[ruleID]; ok && s.cron != nil {
		s.cron.Remove(entryID)
		delete(s.entryMap, ruleID)
	}
	// 从 bbolt 删除
	if s.store != nil {
		return s.store.DeleteCronRule(ruleID)
	}
	return nil
}

// ListRules 列出所有规则。
func (s *Scheduler) ListRules() []CronRule {
	return s.loadRules()
}

// GetRule 按 ID 查单条规则(2026 租户加固:删除端点的归属校验用)。
func (s *Scheduler) GetRule(ruleID string) (CronRule, bool) {
	if rl := s.loadRuleByID(ruleID); rl != nil {
		return *rl, true
	}
	return CronRule{}, false
}

// schedule 把规则加入 cron 引擎。
func (s *Scheduler) schedule(rule CronRule) {
	if s.cron == nil {
		return
	}
	// M4 修复：闭包捕获 ruleID，每次触发重新加载最新规则（而非值拷贝）
	ruleID := rule.ID
	entryID, err := s.cron.AddFunc(rule.CronExpr, func() {
		latest := s.loadRuleByID(ruleID)
		if latest == nil || !latest.Enabled {
			return
		}
		s.executeRule(*latest)
	})
	if err != nil {
		log.Printf("[scheduler] 规则 %s 调度失败: %v", rule.ID, err)
		return
	}
	s.entryMap[rule.ID] = entryID
}

// executeRule 到点执行：生成 TaskRequest 投递。
func (s *Scheduler) executeRule(rule CronRule) {
	log.Printf("[scheduler] 触发规则 %s → agent=%s type=%s", rule.ID, rule.AgentID, rule.TaskType)

	// 生成任务请求
	task := proto.TaskRequest{
		// 任务 ID 带纳秒戳:此前是「时分秒」——同一秒里触发两次(间隔型规则跑久了必然撞上)ID 相同,后一次覆盖前一次的记录
		TaskID:  "cron-" + rule.ID + "-" + fmt.Sprint(uniqueNano()),
		Type:    rule.TaskType,
		AgentID: rule.AgentID,
		Payload: rule.Payload,
		Timeout: rule.Timeout,
	}

	// 持久化任务(复用 store;2026 租户加固:继承规则的租户)
	if s.store != nil {
		now := time.Now().UnixMilli()
		// 新建:ID 已存在时不覆盖(此前落盘出错被丢掉)
		if err := s.store.CreateTask(StoredTask{
			Request:   task,
			Status:    StatusPending,
			CreatedAt: now, // P1-C5 修复:填充时间戳
			UpdatedAt: now, // 否则 reaper 误判超时秒数立即回收
			Submitted: "cron:" + rule.ID,
			Tenant:    rule.Tenant,
		}); err != nil {
			log.Printf("[scheduler] 规则 %s 的任务 %s 落盘失败: %v", rule.ID, task.TaskID, err)
			return
		}
	}

	// 审计
	if s.relay != nil && s.relay.audit != nil {
		s.relay.audit.Log(AuditEntry{
			Event:    "cron_triggered",
			TaskID:   task.TaskID,
			AgentID:  rule.AgentID,
			Type:     rule.TaskType,
			Operator: "cron:" + rule.ID,
			Detail:   "cron:" + rule.CronExpr,
			Tenant:   rule.Tenant,
		})
	}

	// 投递（复用 dispatchTask）
	if s.relay != nil {
		conn := s.relay.agents.Conn(rule.AgentID)
		if conn == nil {
			log.Printf("[scheduler] Agent %s 离线，任务 %s 缓存 pending", rule.AgentID, task.TaskID)
			return
		}
		if err := s.relay.dispatchTask(conn, task); err != nil {
			log.Printf("[scheduler] 投递失败: %v", err)
		}
	}

	// 更新 LastRun
	rule.LastRun = time.Now().UnixMilli()
	s.saveRule(rule)
}

// saveRule 持久化规则。
func (s *Scheduler) saveRule(rule CronRule) error {
	if s.store == nil {
		return nil
	}
	return s.store.SaveCronRule(rule)
}

// loadRules 从 bbolt 加载所有规则。
func (s *Scheduler) loadRules() []CronRule {
	if s.store == nil {
		return nil
	}
	return s.store.LoadCronRules()
}

// loadRuleByID 按 ID 加载单条规则（M4 修复：闭包用此获取最新值）。
func (s *Scheduler) loadRuleByID(ruleID string) *CronRule {
	if s.store == nil {
		return nil
	}
	rules := s.store.LoadCronRules()
	for _, r := range rules {
		if r.ID == ruleID {
			return &r
		}
	}
	return nil
}
