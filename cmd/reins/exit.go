// CLI 退出码定义。
//
// B6/B7 修复:之前所有错误都 exit 1,脚本无法区分"任务失败"vs"网络错误"vs"超时"。
// 现在按语义区分,便于 shell 脚本 $? 判断:
//
//	0  成功
//	1  一般错误(参数错、网络错、未知)
//	2  任务执行失败(Agent 返回 success=false 或非零退出码)
//	3  等待超时或被中断(任务可能仍在运行)
//	4  资源未找到(agent 不在线、task 不存在、要下载的文件不存在)
//	5  策略拦截(Relay 命令策略或文件路径策略拒绝;2026-12-24 起只有策略拒绝才是 5——
//	   文件不存在是 4,路径被占用 / 偏移越界 / Agent 那头打开失败是 1)
package main

import "errors"

// exitCodeFor 把命令返回的 error 映射成进程退出码:exitError(包括被 %w 包了一层的)带语义化 code,
// 否则 1。main 与测试用同一个函数——此前 main 用类型断言,包过的任务失败错误退化成退出码 1。
func exitCodeFor(err error) int {
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code
	}
	return exitGeneric
}

const (
	exitOK       = 0
	exitGeneric  = 1
	exitTaskFail = 2
	exitTimeout  = 3
	exitNotFound = 4
	exitBlocked  = 5
)

// exitError 携带期望的退出码。
// main() 检测 error 是否为此类型,决定退出码。
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

func newExit(code int, msg string) error {
	return &exitError{code: code, msg: msg}
}

// 任务失败(Agent 返回失败结果)
func errTaskFailed(msg string) error {
	return &exitError{code: exitTaskFail, msg: msg}
}

// 等待超时/中断
func errWaitTimeout(msg string) error {
	return &exitError{code: exitTimeout, msg: msg}
}

// 资源未找到
func errNotFound(msg string) error {
	return &exitError{code: exitNotFound, msg: msg}
}

// 策略拦截
func errBlocked(msg string) error {
	return &exitError{code: exitBlocked, msg: msg}
}

// isExitBlocked 判断错误是否为策略拦截终态(Phase1 直连回落逻辑用:
// 策略拒绝不应回落重试,中继路径同样会被 Agent 拒)。
func isExitBlocked(err error) bool {
	e, ok := err.(*exitError)
	return ok && e.code == exitBlocked
}

// isExitFinalRefusal 判断错误是不是 Agent 对这条路径的明确拒绝:策略拦截(5)或文件不存在(4)。
// 被别的错误包过一层的也算(分片流程在前面加了「分片 N:」)。
// 三处在用:Phase1 直连回落逻辑——这两种换到中继路径问的还是同一个 Agent、同样会被拒,不必回落再跑一趟
// (2026-12-24:以前只有上传方向把策略拦截当终态,下载方向一律回落——退出码没错,多一趟请求,
// 外加一行「回落中继路径」);分片流程——同一片不逐片重试,也不当作可重试的整文件失败。
func isExitFinalRefusal(err error) bool {
	var e *exitError
	return errors.As(err, &e) && (e.code == exitBlocked || e.code == exitNotFound)
}
