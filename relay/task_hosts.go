package main

// 任务三模块(生命周期 / 投递 / 结果处理)与 Relay 之间的接线面(2027-01-01 下一轮 P2:依赖收窄)。
//
// 三个模块此前都只拿着整个 *Relay——用没用到靠自觉。现在各自只依赖一个小接口(定义在各自的文件里:
// lifecycleHost / dispatchHost / resultHost,只列真用到的方法);这里是 Relay 实现它们用的只读访问器,
// 外加编译期断言。接口里没有的,模块伸手拿就是编译错误。

// 只读访问器:现取、不缓存(WithStore 可能在 NewRelay 之后才调;模块每次用时再拿)。
func (r *Relay) taskStore() TaskStore        { return r.store }
func (r *Relay) agentRegistry() *Registry    { return r.agents }
func (r *Relay) backlogTable() *backlogTable { return r.backlog }
func (r *Relay) auditLog() *AuditLog         { return r.audit }
func (r *Relay) eventBus() *EventBus         { return r.console }

// 编译期断言:Relay 满足三个模块的依赖接口。
var (
	_ lifecycleHost = (*Relay)(nil)
	_ dispatchHost  = (*Relay)(nil)
	_ resultHost    = (*Relay)(nil)
)
