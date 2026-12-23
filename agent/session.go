package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os/exec"
	"regexp"
	"runtime"
	"sync"
	"time"

	"github.com/V-T-V/reins/proto"
)

// SessionManager 管理交互式 shell 会话。
//
// H3：终端不走 Executor 接口（无终态），由 recvLoop 直接驱动。
// 会话用内存注册表（不进 bbolt），Agent 重启后会话丢失（符合 RMM 交互预期）。
//
// H3 第一阶段用纯 os/exec 管道（有回显但无 Tab 补全/方向键）。
// H4 会替换为 ConPTY（完整终端体验）。
type SessionManager struct {
	mu       sync.Mutex
	sessions map[string]*ShellSession
}

// ShellSession 一个交互式 shell 会话。
type ShellSession struct {
	ID        string
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	cancel    context.CancelFunc
	lastInput time.Time
	recorder  *SessionRecorder // L1: 会话录屏
}

// NewSessionManager 构造会话管理器。
func NewSessionManager() *SessionManager {
	return &SessionManager{sessions: make(map[string]*ShellSession)}
}

// available 检查终端是否可用(H4 的 ConPTY 可用时升级)。
func (sm *SessionManager) available() bool {
	return true // 管道模式总是可用
}

// sessionIDRe 会话 ID 只认这套字符:它来自 Relay,又直接拼成录屏文件名(<ID>.cast)——
// 带路径分隔符 / 「..」的 ID 会把录屏写到 recordings 目录外面去。首位必须是字母或数字,最长 128。
var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// shellDrainGrace 进程退出之后,等读协程把管道里的输出读完(读到 EOF)的宽限期。
const shellDrainGrace = 5 * time.Second

func (sm *SessionManager) get(sessionID string) (*ShellSession, bool) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	s, ok := sm.sessions[sessionID]
	return s, ok
}

// OpenSession 启动持久 shell 进程，stdout/stderr 经 outputCb 回调推送。
// 会话 ID 不合法、或者已经有会话在用它:不起进程,返回错误。
func (sm *SessionManager) OpenSession(sessionID string, cols, rows int, shell string, outputCb func(proto.ShellOutput)) error {
	if !sessionIDRe.MatchString(sessionID) {
		return fmt.Errorf("会话 ID 不合法")
	}
	// 选择 shell
	if shell == "" {
		if runtime.GOOS == "windows" {
			shell = "powershell.exe"
		} else {
			shell = "bash"
		}
	}
	// 这个 ID 已有会话在用:拒绝。此前直接覆盖——旧 shell 进程成了没人管的孤儿(表里已经没有它,
	// 断线时的 CloseAll、空闲回收都够不着),旧会话的 stdout 还会录进新会话的录屏文件,
	// 它退出时按 ID 把新会话关掉。
	if _, inUse := sm.get(sessionID); inUse {
		return fmt.Errorf("会话 %s 已在使用", sessionID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, shell)
	setProcAttr(cmd) // P1-A1:进程组,防孙进程孤儿
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		stdin.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		stdin.Close()
		stdout.Close()
		return err
	}

	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}

	session := &ShellSession{
		ID:        sessionID,
		cmd:       cmd,
		stdin:     stdin,
		cancel:    cancel,
		lastInput: time.Now(),
	}
	// L1: 启动会话录屏(asciinema v2 格式)
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	rec, recErr := NewSessionRecorder(sessionID, agentBizID, cols, rows)
	if recErr == nil {
		session.recorder = rec
	} // 录屏失败不阻塞会话
	// 登记:不存在才登记。起进程的这段时间里同一个 ID 被别人登记了,就把刚起的这个收掉。
	if !sm.add(session) {
		session.shutdown()
		return fmt.Errorf("会话 %s 已在使用", sessionID)
	}

	// 读 stdout → outputCb
	var readers sync.WaitGroup
	readers.Add(2)
	go func() {
		defer readers.Done()
		pipeToOutput(stdout, session.recorder, sessionID, "stdout", outputCb)
	}()
	// 读 stderr → outputCb
	go func() {
		defer readers.Done()
		pipeToOutput(stderr, nil, sessionID, "stderr", outputCb)
	}()
	// 等进程退出 → 发 exit output
	go func() {
		// 先等读协程把输出读完(读到 EOF)再 Wait:Wait 会关掉管道——先 Wait 会丢掉最后一段输出,
		// Exit 帧也会排在这些输出前面(CLI 的 reins shell 收到 Exit 就退出,录屏也在这之后关掉)。
		// 子进程起的后台进程还攥着管道时读不到 EOF:不等它,宽限期一到照常收尾。
		drained := make(chan struct{})
		go func() {
			readers.Wait()
			close(drained)
		}()
		select {
		case <-drained:
		case <-time.After(shellDrainGrace):
		}
		err := cmd.Wait()
		exitCode := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				exitCode = ee.ExitCode()
			} else {
				exitCode = -1
			}
		}
		outputCb(proto.ShellOutput{
			SessionID: sessionID,
			Exit:      true,
			ExitCode:  exitCode,
		})
		sm.closeIf(session, "process exited")
	}()

	log.Printf("[shell] 会话 %s 已开启 (shell=%s)", sessionID, shell)
	return nil
}

// WriteInput 向会话 stdin 写入字节。
func (sm *SessionManager) WriteInput(sessionID string, data []byte) error {
	sm.mu.Lock()
	session, ok := sm.sessions[sessionID]
	if ok {
		session.lastInput = time.Now() // 与空闲回收读它在同一把锁下
	}
	sm.mu.Unlock()
	if !ok {
		return fmt.Errorf("会话不存在: %s", sessionID)
	}
	_, err := session.stdin.Write(data)
	return err
}

// shutdown 收掉会话自己的东西(进程 / stdin / 录屏),不动登记表。
func (s *ShellSession) shutdown() {
	s.cancel()
	s.stdin.Close()
	// L1: 关闭录屏文件
	if s.recorder != nil {
		s.recorder.Close()
	}
}

// CloseSession 关闭会话。
func (sm *SessionManager) CloseSession(sessionID, reason string) {
	sm.mu.Lock()
	session, ok := sm.sessions[sessionID]
	if ok {
		delete(sm.sessions, sessionID)
	}
	sm.mu.Unlock()
	if !ok {
		return
	}
	session.shutdown()
	log.Printf("[shell] 会话 %s 已关闭 (reason=%s)", sessionID, reason)
}

// CloseAll 关闭所有会话（连接断开时调用，防资源泄漏）。
func (sm *SessionManager) CloseAll() {
	sm.mu.Lock()
	ids := make([]string, 0, len(sm.sessions))
	for id := range sm.sessions {
		ids = append(ids, id)
	}
	sm.mu.Unlock()
	for _, id := range ids {
		sm.CloseSession(id, "connection closed")
	}
}

// ReapIdle 清理空闲超时的会话。
func (sm *SessionManager) ReapIdle(timeout time.Duration) {
	sm.mu.Lock()
	var stale []string
	now := time.Now()
	for id, s := range sm.sessions {
		if now.Sub(s.lastInput) > timeout {
			stale = append(stale, id)
		}
	}
	sm.mu.Unlock()
	for _, id := range stale {
		sm.CloseSession(id, "idle timeout")
	}
}

// add 把会话登记进表:这个 ID 还没人用才登记。
func (sm *SessionManager) add(s *ShellSession) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if _, taken := sm.sessions[s.ID]; taken {
		return false
	}
	sm.sessions[s.ID] = s
	return true
}

// closeIf 表里登记的还是 s 时才按 reason 收掉它。
func (sm *SessionManager) closeIf(s *ShellSession, reason string) {
	sm.mu.Lock()
	if cur, ok := sm.sessions[s.ID]; !ok || cur != s {
		sm.mu.Unlock()
		return
	}
	delete(sm.sessions, s.ID)
	sm.mu.Unlock()
	s.shutdown()
	log.Printf("[shell] 会话 %s 已关闭 (reason=%s)", s.ID, reason)
}

// pipeToOutput 从 reader 读字节，经 outputCb 推送 ShellOutput。
// rec 是这条会话自己的录屏器。
func pipeToOutput(reader io.Reader, rec *SessionRecorder, sessionID, stream string, cb func(proto.ShellOutput)) {
	buf := make([]byte, 4096)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			data := buf[:n]
			// L1: 录屏(只录 stdout,不录 stderr 噪音)
			if stream == "stdout" {
				rec.WriteOutput(data) // nil 上调用是空操作
			}
			cb(proto.ShellOutput{
				SessionID: sessionID,
				DataB64:   base64.StdEncoding.EncodeToString(data),
				Stream:    stream,
			})
		}
		if err != nil {
			return
		}
	}
}

// 全局 SessionManager 实例。
var sessions = NewSessionManager()
