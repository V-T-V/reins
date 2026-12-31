package main

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/V-T-V/reins/proto"
)

// CronRule/bucketCrons 已拆入 internal/taskstore;本包经 store_alias.go 引用。

// Scheduler 定时任务调度器。
//
// 用 robfig/cron/v3 做调度引擎，规则持久化到 bbolt。
// 到点时生成 TaskRequest 经 Deliver 投递（复用现有任务链路）。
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

// AddRule 新增定时规则并持久化 + 调度。ID 已存在一律拒绝(别的字段要改请先删除再建;启用 / 禁用走 SetEnabled)。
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
	// `@every` 不足 1 秒的拒绝:引擎按秒调度——`@every 100ms` 修前建得出来(201),实际每秒触发一次
	// (2026-12-27 真机:3.2 秒 4 条任务,与 `@every 1s` 一样)。接受一个不会按字面执行的表达式,还容易被当成每秒十次。
	if d, ok := everyDuration(rule.CronExpr); ok && d < time.Second {
		return fmt.Errorf("间隔不能小于 1 秒(引擎按秒调度,%s 实际是每秒一次)", rule.CronExpr)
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
	// 禁用的规则不登记进 cron 引擎(与 Start() 一致);启用时再登记(SetEnabled)
	if rule.Enabled {
		s.schedule(rule)
	}
	log.Printf("[scheduler] 新增规则 %s: %s → agent=%s type=%s enabled=%v",
		rule.ID, rule.CronExpr, rule.AgentID, rule.TaskType, rule.Enabled)
	return nil
}

// errCronRuleNotFound 规则不存在(HTTP 层映射成 404)。
var errCronRuleNotFound = errors.New("规则不存在")

// SetEnabled 启用 / 禁用规则(2026-12-27 第五轮第四十批)。规则不存在返回 errCronRuleNotFound;
// 别的字段要改还是先删除再建。
//
// 此前没有这条路:`cron add -disabled` 建出来的规则只能删了重建(CLI 没有子命令、REST 一律 405、同一个 ID 再建 409)。
// 已经是目标状态时什么都不改;启用时登记进 cron 引擎,禁用时摘掉(到点回调里另有 Enabled 检查兜底)。
func (s *Scheduler) SetEnabled(ruleID string, enabled bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rule := s.loadRuleByID(ruleID)
	if rule == nil {
		return fmt.Errorf("%w: %s", errCronRuleNotFound, ruleID)
	}
	if rule.Enabled == enabled {
		return nil
	}
	rule.Enabled = enabled
	if err := s.saveRule(*rule); err != nil {
		return fmt.Errorf("持久化失败: %w", err)
	}
	if s.cron == nil {
		return nil
	}
	entryID, scheduled := s.entryMap[ruleID]
	if enabled && !scheduled {
		s.schedule(*rule)
	} else if !enabled && scheduled {
		s.cron.Remove(entryID)
		delete(s.entryMap, ruleID)
	}
	state := "禁用"
	if enabled {
		state = "启用"
	}
	log.Printf("[scheduler] 规则 %s %s", ruleID, state)
	return nil
}

// NextRun 规则下一次触发时刻(毫秒);没登记进 cron 引擎(禁用 / 刚登记还没排上)返回 0。
func (s *Scheduler) NextRun(ruleID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cron == nil {
		return 0
	}
	entryID, ok := s.entryMap[ruleID]
	if !ok {
		return 0
	}
	next := s.cron.Entry(entryID).Next
	if next.IsZero() {
		return 0
	}
	return next.UnixMilli()
}

// everyDuration 表达式是 `@every <时长>` 时返回时长(ParseDuration 的写法;解析不了返回 false——交给后面的表达式校验报错)。
func everyDuration(expr string) (time.Duration, bool) {
	rest := strings.TrimSpace(expr)
	if len(rest) < 7 || !strings.EqualFold(rest[:7], "@every ") {
		return 0, false
	}
	d, err := time.ParseDuration(strings.TrimSpace(rest[7:]))
	if err != nil {
		return 0, false
	}
	return d, true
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

// ListRules 列出所有规则,带上下一次触发时刻(NextRun;没登记进 cron 引擎的为 0)。
func (s *Scheduler) ListRules() []CronRule {
	rules := s.loadRules()
	for i := range rules {
		rules[i].NextRun = s.NextRun(rules[i].ID)
	}
	return rules
}

// GetRule 按 ID 查单条(带 NextRun)。2026 租户加固:删除 / 启用端点的归属校验用。
func (s *Scheduler) GetRule(ruleID string) (CronRule, bool) {
	if rl := s.loadRuleByID(ruleID); rl != nil {
		rl.NextRun = s.NextRun(ruleID)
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
//
// 2026-12-27 第五轮第四十批:建任务这一步与删规则互斥。回调读到规则之后规则可能已经被删——
// 修前照样建任务(Agent 离线就攒成没人管的排队任务:规则不在了,删规则时的清理也早过去了);
// 执行完又无条件把手里的规则整条写回去(更新 last_run),删掉的规则躺在库里,下次启动时复活。
// 现在建任务前拿锁再看一眼;建完任务才被删的,由删规则那一头撤回还没投递的(Relay.cancelQueuedCronTasks)。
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
	// 单帧上限兜底(2026-12-27 第五轮第四十一批,见 tasksize.go):闸之前建下的超大规则——不建任务。
	// 建了也投不出去,每次到点都会去断 Agent 的连接。
	if n, tooBig := taskTooLarge(task); tooBig {
		log.Printf("[scheduler] 规则 %s 的载荷 %d 字节超过上限 %d 字节,这次不执行", rule.ID, n, maxTaskPayloadBytes)
		if s.relay != nil && s.relay.audit != nil {
			s.relay.audit.Log(AuditEntry{
				Event: "task_oversized", AgentID: rule.AgentID, Type: rule.TaskType, Operator: "cron:" + rule.ID,
				Detail: fmt.Sprintf("规则 %s 的载荷 %d 字节,上限 %d MiB", rule.ID, n, maxTaskPayloadBytes>>20), Tenant: rule.Tenant,
			})
		}
		return
	}

	// 持久化任务(复用 store;2026 租户加固:继承规则的租户)。锁只罩住「再看一眼规则 + 建任务」:
	// 投递要写 WS(可能等到超时),不能拿着调度器的锁做。没开持久化时规则只在内存里,无从再看一眼,照旧执行。
	var createErr error
	s.mu.Lock()
	if s.store != nil {
		if latest := s.loadRuleByID(rule.ID); latest == nil || !latest.Enabled {
			s.mu.Unlock()
			log.Printf("[scheduler] 规则 %s 已删除或已禁用,这次不执行", rule.ID)
			return
		}
		// 新建:ID 已存在时不覆盖(此前落盘出错被丢掉)。创建规则只有一份(生命周期模块的 createTaskRecord——
		// 调度器自己拿着存储、不经 Relay,所以调那一份;时间戳在那里填,否则 reaper 误判超时秒数立即回收)
		if _, err := createTaskRecord(s.store, Submission{
			Request: task, Tenant: rule.Tenant, Operator: "cron:" + rule.ID, Source: "cron",
		}); err != nil {
			createErr = err
		}
	}
	s.mu.Unlock()
	if createErr != nil {
		log.Printf("[scheduler] 规则 %s 的任务 %s 落盘失败: %v", rule.ID, task.TaskID, createErr)
		return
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

	// 投递（复用 Deliver）
	if s.relay != nil {
		conn := s.relay.agents.Conn(rule.AgentID)
		if conn == nil {
			log.Printf("[scheduler] Agent %s 离线，任务 %s 缓存 pending", rule.AgentID, task.TaskID)
		} else if _, err := s.relay.dispatcher().Deliver(conn, task); err != nil {
			log.Printf("[scheduler] 投递失败: %v", err)
		}
	}

	// 更新 LastRun:拿锁再确认规则还在——删了就不写(修前无条件整条覆盖,把删掉的规则写回去)
	s.mu.Lock()
	if cur := s.loadRuleByID(rule.ID); cur != nil {
		cur.LastRun = time.Now().UnixMilli()
		if err := s.saveRule(*cur); err != nil {
			log.Printf("[scheduler] 规则 %s 写 last_run 失败: %v", rule.ID, err)
		}
	}
	s.mu.Unlock()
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
