package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/V-T-V/reins/proto"
)

// TransferBufferSize 流式传输缓冲大小（256KB，平衡吞吐与内存）。
const TransferBufferSize = 256 * 1024

// TransferEngine 管理 Agent 侧的大文件传输会话。
//
// J1 核心：用二进制 WS 帧直接传原始字节（去掉 base64），io.Copy 流式（不全载入内存），
// SHA256 增量校验（io.MultiWriter），.part 临时文件支持断点续传。
// 不经 bbolt/Executor/任务状态机——文件传输是独立会话。
type TransferEngine struct {
	mu        sync.Mutex
	sessions  map[string]*transferSession
	policy    *fileTransferPolicy // B3 修复：路径校验
	workspace string              // FT:相对路径解析基准(避免落到 SYSTEM CWD)
	// R1 修复:upload path 互斥,防并发同 path 双写 .part。
	// 键是 pathKey(路径)——同一个文件不管怎么写,键都一样(2026-12-26 起,第五轮第二十六批:此前按原始字符串算,
	// 大小写不同、经由符号链接 / 目录联接的另一条写法能绕过互斥);值是占它的那条上传写出来的原始路径(孤儿清扫按它比对)。
	pathInUse map[string]string
	// 孤儿分片清扫的两条依据(2026-12-25,见 sweepOrphanParts):
	//   familySeen——每个分片家族(名字去掉 .ftpartNNNN[.part] 之后的基名)最近一次有分片开始接收的时刻。
	//     清扫据此放过「同一次上传里早已传完、只是放了超过阈值」的分片。
	//   ownedTemp——本进程里 Agent 自己打开过用于写的 .part 临时文件(整文件上传的半成品);清扫只删这些。
	familySeen map[string]time.Time
	ownedTemp  map[string]time.Time
	// P2-12:发送限速(下载方向 Agent→Relay)。nil/速率 0 = 不限。
	// 并发下载吃满上行会挤死心跳 WS(无包超时被判死重连)。
	sendLimiter *byteRateLimiter
	// Q4:文件传输累计计数器(原子操作,无锁)。供未来 metrics 端点/健康检查读取。
	uploadBytes   atomic.Int64
	downloadBytes atomic.Int64
	uploadCount   atomic.Int64
	downloadCount atomic.Int64
	failedCount   atomic.Int64
	// D(路径级指标):直连路径(P1)累计字节/次数——与中继路径分流可见,
	// 部署验证直连命中率与回落频率的观测面。
	directBytes atomic.Int64
	directCount atomic.Int64
	// 续传 / 已满快路径前把已有的 .part 喂给哈希的字节数(累计;测试据此看一次续传重算了多少)。
	hashFed atomic.Int64
	// 只在测试里设:设了就把「把半截喂给哈希」这一步弄失败——参数是已经喂了多少字节,返回非 nil 就停
	// (考半截读不了时的收尾、算到一半被打断时留下了什么)。
	feedFail func(fed int64) error
}

// SetSendRateLimit 设置发送(下载方向)限速,bytesPerSec<=0 关闭。
func (te *TransferEngine) SetSendRateLimit(bytesPerSec float64) {
	te.mu.Lock()
	defer te.mu.Unlock()
	te.sendLimiter = newByteRateLimiter(bytesPerSec)
}

// fileTransferPolicy 复用 executors.FilePolicy 的路径校验逻辑。
// Agent 侧没有 executors 包依赖，这里用独立类型 + 注入校验函数。
type fileTransferPolicy struct {
	check func(string) error
}

// 全局实例。
var transfers = &TransferEngine{
	sessions:  make(map[string]*transferSession),
	pathInUse: make(map[string]string),
	policy:    &fileTransferPolicy{check: allowAllPaths}, // 默认放行，由 Agent 初始化时注入
}

// allowAllPaths 默认放行（向后兼容）。
func allowAllPaths(string) error { return nil }

// SetPolicy 注入路径校验函数（由 Agent 从 executors.FilePolicy 适配）。
func (te *TransferEngine) SetPolicy(check func(string) error) {
	te.policy = &fileTransferPolicy{check: check}
}

// SetWorkspace 注入 workspace 目录(相对路径解析基准)。
// FT 修复:Agent 以 SYSTEM 身份运行时 CWD=C:\Windows\System32,
// 相对路径会落到系统目录。注入 workspace 后,相对路径统一解析到 workspace。
func (te *TransferEngine) SetWorkspace(ws string) {
	te.workspace = ws
}

// SnapshotStats 读取传输计数器快照(V1:心跳上报给 Relay)。
// 返回 5 个累计值,原子读无锁。
func (te *TransferEngine) SnapshotStats() (ub, db, uc, dc, fc int64) {
	return te.uploadBytes.Load(), te.downloadBytes.Load(),
		te.uploadCount.Load(), te.downloadCount.Load(), te.failedCount.Load()
}

// SnapshotDirectStats 读取直连路径计数快照(D:路径级指标)。
func (te *TransferEngine) SnapshotDirectStats() (bytes, count int64) {
	return te.directBytes.Load(), te.directCount.Load()
}

// CountDirect 直连传输成功计量(D:由 xferdirect 数据面回调)。
func (te *TransferEngine) CountDirect(n int64) {
	te.directBytes.Add(n)
	te.directCount.Add(1)
}

// ActiveSessions 当前活跃传输会话数(gauge)。
func (te *TransferEngine) ActiveSessions() int {
	te.mu.Lock()
	defer te.mu.Unlock()
	return len(te.sessions)
}

// HasSession 这个 ID 的会话还在不在。
func (te *TransferEngine) HasSession(transferID string) bool {
	te.mu.Lock()
	defer te.mu.Unlock()
	_, ok := te.sessions[transferID]
	return ok
}

// releasePath 释放 path 占用标记(R1 互斥的配套释放)。
// 所有 upload session 退出路径(成功/失败/取消)都应调用。
func (te *TransferEngine) releasePath(path string) {
	te.mu.Lock()
	delete(te.pathInUse, path)
	te.mu.Unlock()
}

// sessionHoldsPath 这条会话有没有在它的路径上占位。路径占用只有上传会去占(初始化中的占位是替上传占的);
// 下载不查也不占——它读的是正式文件,上传写的是 .part。
func sessionHoldsPath(s *transferSession) bool { return s.path != "" && s.direction != "download" }

// releaseSessionPathLocked 会话退出时放掉它占着的路径(调用方持有 te.mu)。
// 只放自己占过的(2026-12-26 起,第五轮第二十五批):此前不分方向,下载的收尾(读完 / 取消 / 中断 / 空闲清扫)照样
// delete(pathInUse, 自己的路径)——删掉的是同一条路径上正在进行的上传占的那一份,之后第二次上传就被接受了,
// 还被当成第一次的续传(真机上:第二个会话从第一个已写的字节接着写)。两个会话往同一个 .part 里写,落盘的内容是
// 两边交错出来的,而上传的摘要只对各自收到的字节算、不重读磁盘——报成功的未必是一份好文件。
// 按占的时候记下的键放,不现算(现算要做几次 stat,这里持着锁;占的时候目标多半还不存在、放的时候已经在了,
// 两次算出来的也不保证是同一个——目标自己是个符号链接时就不是)。占路径和记键在同一处一起做。
func (te *TransferEngine) releaseSessionPathLocked(s *transferSession) {
	if sessionHoldsPath(s) {
		delete(te.pathInUse, s.heldKey)
	}
}

// tryCompleteFullPart 是 R2 已满快路径:当 .part 文件已达到声明大小,
// 直接算 hash → 校验 → rename 成正式文件,返回 (sha256Hex, 是否成功)。
// 成功后 .part 已清理(renamed),调用方需释放 pathInUse 并发 complete。
// 失败时 .part 被删除(校验/rename 失败),返回 ("", false) 让调用方从头开始。
// abandoned 返回 true = 这次初始化已经作废(连接断了):算到哪算哪,.part 原样留着就返回 ("", false),由调用方收手。
func (te *TransferEngine) tryCompleteFullPart(init proto.FileTransferInit, partPath string, size int64, abandoned func() bool) (string, bool) {
	// 这条路径上 .part 无论成败都不在了(改名或删除):从「自己写过的半成品」里划掉,它的哈希检查点一起删。
	// 半路作废的例外:.part 还在,两样都留着。
	kept := false
	defer func() {
		if kept {
			return
		}
		removeHashCheckpoint(partPath)
		te.mu.Lock()
		delete(te.ownedTemp, partPath)
		te.mu.Unlock()
	}()
	h := sha256.New()
	// 有哈希检查点就只补算检查点之后的那一截(2026-12-25);这里不落检查点——半截马上就改名或删除了
	if _, err := te.feedPartToHash(partPath, size, h, false, abandoned); err != nil {
		if errors.Is(err, errInitAbandoned) {
			kept = true
			return "", false
		}
		log.Printf("[xfer] 已满快路径 hash 失败 %s: %v", init.TransferID, err)
		os.Remove(partPath)
		return "", false
	}
	// 检查点就在末尾、一块都不用算的时候上面问不到:改名之前再看一眼
	if abandoned != nil && abandoned() {
		kept = true
		return "", false
	}
	hashHex := hex.EncodeToString(h.Sum(nil))
	// 校验(若 Console 提供了 expectedSHA256)
	if init.SHA256 != "" && hashHex != init.SHA256 {
		log.Printf("[xfer] 已满快路径校验失败 %s: 期望 %s 实际 %s", init.TransferID, shortHash(init.SHA256), shortHash(hashHex))
		os.Remove(partPath)
		return "", false
	}
	// rename 成正式文件
	if err := os.Rename(partPath, init.Path); err != nil {
		log.Printf("[xfer] 已满快路径 rename 失败 %s: %v(删除 .part 强制重传)", init.TransferID, err)
		os.Remove(partPath) // 强制删除,避免死循环(下次重传从头开始)
		return "", false
	}
	log.Printf("[xfer] 已满快路径完成 %s: %d bytes sha256=%s", init.TransferID, size, hashHex[:16])
	return hashHex, true
}

// shortHash 日志用:摘要字段来自请求方,长度不定,不能定长切片(短于 16 字符会 panic,
// 而 panic 发生在收尾之前——会话与路径占用都泄漏)。
func shortHash(s string) string {
	if len(s) > 16 {
		return s[:16]
	}
	return s
}

// resolveToWorkspace 把相对路径解析到 workspace(而非 CWD)。
// 绝对路径原样返回。
func resolveToWorkspace(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	ws := transfers.workspace
	if ws == "" {
		return path // 无 workspace 配置,保持原样(向后兼容)
	}
	return filepath.Join(ws, path)
}

// pathKey 路径占用的键:同一个文件不管怎么写,键都一样(2026-12-26 起,第五轮第二十六批)。
//   - 符号链接:解析到真实位置。上传的目标这会儿多半还不存在,解析不了就解析它所在的目录、
//     目录里的名字照抄——和「文件已经在那儿」时解析出来的多半是同一个键(目标自己是个符号链接时例外,
//     所以占的时候算一次记在会话上,放的时候按记下的那个放);
//   - Windows 的目录联接:它不算符号链接,filepath.EvalSymlinks 不跟它,另外解析(pastJunctions);
//   - Windows 的文件名不分大小写:统一小写(按 Unicode 小写,NTFS 自己的对照表在个别非 ASCII 字符上可能不同);
//   - 斜杠方向、多余的点和 ..:filepath.Clean 已经归一;长路径前缀 \\?\ 去掉。
//
// 解析不了(目录也不在了)就按绝对路径算。8.3 短名、映射盘符和它背后的 UNC 路径这些不处理。
// 会做几次 stat,别在 te.mu 里调。
func pathKey(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		dir, base := filepath.Split(abs)
		if rd, derr := filepath.EvalSymlinks(filepath.Clean(dir)); derr == nil {
			real = filepath.Join(rd, base)
		} else {
			real = abs
		}
	}
	if runtime.GOOS == "windows" {
		real = pastJunctions(real)
	}
	real = strings.TrimPrefix(real, `\\?\`)
	if runtime.GOOS == "windows" {
		return strings.ToLower(real)
	}
	return real
}

// pastJunctions Windows 的目录联接(mount point)是「名字替代」的重解析点,却不算符号链接:filepath.EvalSymlinks 不跟它,
// 经由它的路径(下面的文件已经在也一样)反而整条解析不了。os.Readlink 读得出它的目标。从里往外找祖先里的联接,
// 换成它的目标再解析一遍(目标里可能还有符号链接或联接;文件还不存在就只解析目录那部分)。
// 换过之后回到开头再找:最多 32 次,联接互相指成环时到顶就停。
func pastJunctions(path string) string {
	for hops := 0; hops < 32; hops++ {
		next, found := swapJunction(path)
		if !found {
			return path
		}
		if real, err := filepath.EvalSymlinks(next); err == nil {
			path = real
		} else if rd, derr := filepath.EvalSymlinks(filepath.Dir(next)); derr == nil {
			path = filepath.Join(rd, filepath.Base(next))
		} else {
			path = next
		}
	}
	return path
}

// swapJunction 从里往外找第一个读得出目标的祖先目录(符号链接上一步已经解析掉了,读得出目标的就是目录联接),
// 返回换成它的目标之后的路径(联接下面那几层原样带上)。没找到时 found=false。
// 只换成真实存在的目标:卷挂载点也是这种重解析点,读出来的「目标」是 Volume{…}\——不是路径;悬空的链接也一样,
// 换过去就是换到一个到不了的位置,不如保留原来的写法。
func swapJunction(path string) (string, bool) {
	rest := filepath.Base(path)
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if target, err := os.Readlink(dir); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(dir), target)
			}
			if _, err := os.Stat(target); err == nil {
				return filepath.Join(target, rest), true
			}
		}
		if filepath.Dir(dir) == dir {
			return path, false
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

type transferSession struct {
	id        string
	direction string // upload / download
	path      string
	// 这条会话占路径时用的键(pathKey(path) 算的那一个;上传和替上传占位的初始化占位才有)。放的时候按它放,
	// 不重算——占的时候目标多半还不存在,放的时候已经在了,两次算出来的不保证是同一个(目标自己是符号链接时就不是)。
	heldKey        string
	file           *os.File
	hash           hash.Hash // C2:增量 SHA256(每次 Write 时更新,isLast 时直接 Sum)
	bytesDone      int64
	total          int64
	limit          int64  // O3:download 分片模式本次最多读取的字节数(0=读到 EOF)
	expectedSHA256 string // M8: Console 预算的摘要,完成时比对
	startTime      time.Time
	lastProg       time.Time // 进度限流
	cancel         context.CancelFunc
	// P0-D1 修复:per-session 互斥锁。
	// recvLoop 对每个上传帧 `go handleUploadData`,多 goroutine 并发操作同一 session。
	// 此锁保证 file.Write + hash.Write + bytesDone 串行化,杜绝乱序写入与 data race。
	mu sync.Mutex
	// 直连会话(2026-12-24):数据走 xfer_listen,不经过控制通道。
	direct bool
	// 有一条流正在发(2026-12-24):空闲清扫不碰它,这条流自己会收尾(EOF / 写失败 / 取消)。
	streaming bool
	// 哈希检查点(2026-12-25,见 xferhashck.go):带期望摘要的上传才落(hashCkPath 为空 = 不落)。
	// resumeBase 是会话建立时半截已有的字节数——文件的偏移 = resumeBase + bytesDone;hashCkNext 是下一个该落检查点的偏移。
	resumeBase int64
	hashCkPath string
	hashCkNext int64
	// 「初始化中」的占位会话(direction == "init",2026-12-26):准备文件还没做完,准备的动作在自己的协程里。
	// 这期间到了的取消 / 中断记在 initAbort 上("cancel" / "interrupt"),做完再照办;path 是它占着的上传路径
	// (空 = 没占)。两个都由 te.mu 保护。
	initAbort string
}

// MarkDirect 把一个会话记成直连的(数据走 xfer_listen,不经过控制通道)。
func (te *TransferEngine) MarkDirect(transferID string) {
	te.mu.Lock()
	if s := te.sessions[transferID]; s != nil {
		s.direct = true
	}
	te.mu.Unlock()
}

// HandleInit 处理 file_xfer_init：准备文件，返回 ready（含续传偏移）。
//
// 同一个 transferID 的会话还在时拒绝（2026-12-24）。以前是无条件覆盖：旧会话的文件句柄没人关、
// 它占着的路径要到重连才清（旧会话收尾时放的是新会话登记的路径）。Relay 那头重复的 ID 本来就回 409，
// 这里的重复只可能是重放或缺陷。
//
// 这里是同步做完的版本(测试在用);读循环走 HandleInitAsync、直连监听走 HandleInitDirect(2026-12-26 起)。
func (te *TransferEngine) HandleInit(init proto.FileTransferInit) proto.FileTransferReady {
	placeholder, refuse := te.claimInit(&init, false)
	if refuse != nil {
		return *refuse
	}
	ready, _ := te.finishInit(init, placeholder)
	return ready
}

// HandleInitDirect 直连监听用的版本:同步做完,占位从一开始就是直连的——控制通道重连(CloseAll)不撤它。
// 直连的初始化走的是另一条连接,不该跟着控制通道一起作废。
func (te *TransferEngine) HandleInitDirect(init proto.FileTransferInit) proto.FileTransferReady {
	placeholder, refuse := te.claimInit(&init, true)
	if refuse != nil {
		return *refuse
	}
	ready, _ := te.finishInit(init, placeholder)
	return ready
}

// HandleInitAsync 读循环用的版本:占住 transferID 就返回,准备文件在自己的协程里做,做完经 done 交回 ready。
//
// 准备文件可能很久:续传时要把已有的 .part 读一遍喂给 SHA-256(旧版本 Agent 留下的半截没有哈希检查点,
// 整个算一遍)、.part 已满时的快路径也是整文件算一遍。以前都在读循环里同步做——算多久读循环卡多久,
// 这个 Agent 上别的隧道、任务、文件传输全排在后面(同第五轮第二十批的隧道拨号)。
// 做到一半被取消 / 中断 / 断线作废的,不调 done:没有人等它的 ready 了。
func (te *TransferEngine) HandleInitAsync(init proto.FileTransferInit, done func(proto.FileTransferReady)) {
	placeholder, refuse := te.claimInit(&init, false)
	if refuse != nil {
		done(*refuse)
		return
	}
	go safeCall("xfer_init_prepare", func() {
		defer te.dropPlaceholder(placeholder) // 半路 panic 留下的占位从这里撤(正常返回时它已经不在表里)
		if ready, live := te.finishInit(init, placeholder); live {
			done(ready)
		}
	})
}

// xferInitHook 测试用:占住 transferID 之后、耗时部分开始之前调一次(测试拿它把初始化卡住)。生产里是 nil。
var xferInitHook func(transferID string) //nolint:gochecknoglobals // 测试用

func callXferInitHook(transferID string) {
	if xferInitHook != nil {
		xferInitHook(transferID)
	}
}

// initAbandonedReason 初始化做到一半连接断了:这次不算数(见 finishInit)。
const initAbandonedReason = "初始化已作废(连接已断开)"

// errInitAbandoned 初始化做到一半作废了(连接断了),算哈希的那段半路停下。
var errInitAbandoned = errors.New("初始化已作废")

// claimInit 解析路径、占住 transferID:放进一个「初始化中」的占位会话(查与占在同一段锁里:并发的两个 init
// 建不出两个会话)。ID 已有会话返回拒绝的 ready。
func (te *TransferEngine) claimInit(init *proto.FileTransferInit, direct bool) (placeholder *transferSession, refuse *proto.FileTransferReady) {
	// FT 修复:相对路径解析到 workspace(而非 SYSTEM 的 CWD C:\Windows\System32)。
	// 之前相对路径 "foo.zip" 会落到 SYSTEM 的 CWD,导致文件散落在系统目录。
	// 现在统一 join 到 workspace(Agent 启动时配置),与路径策略 Check 的行为一致。
	init.Path = resolveToWorkspace(init.Path)

	placeholder = &transferSession{id: init.TransferID, direction: "init", direct: direct, startTime: time.Now(), lastProg: time.Now()}
	te.mu.Lock()
	if _, live := te.sessions[init.TransferID]; live {
		te.mu.Unlock()
		log.Printf("[xfer] 拒绝重复的 transferID %s", init.TransferID)
		ready := refused(&proto.FileTransferReady{TransferID: init.TransferID}, proto.RefuseBusy, "传输 ID 已在进行中")
		return nil, &ready
	}
	te.sessions[init.TransferID] = placeholder
	te.mu.Unlock()
	return placeholder, nil
}

// finishInit 占住 transferID 之后的准备动作与收尾。live = 这个结果还算数(没被取消 / 中断 / 断线作废)。
//
// 准备动作跑在自己的协程里,这期间别的消息照样在读循环里处理,所以 Cancel / Interrupt / CloseAll 可能赶在它做完之前到:
//   - 取消 / 中断记在占位会话上(initAbort),做完再照办——这会儿就把占位撤掉的话,同一个 ID 的另一次初始化
//     能挤进来,两次初始化同时动一个 .part;
//   - 断线(CloseAll)会把占位从表里撤掉:准备动作半路收手(handleInitClaimed),这里什么都不登记、什么都不回。
func (te *TransferEngine) finishInit(init proto.FileTransferInit, placeholder *transferSession) (ready proto.FileTransferReady, live bool) {
	callXferInitHook(init.TransferID)
	ready, sess := te.handleInitClaimed(init, placeholder)
	te.mu.Lock()
	abort := placeholder.initAbort
	cur := te.sessions[init.TransferID]
	switch {
	case cur == placeholder:
		delete(te.sessions, init.TransferID) // 被拒 / 已满快路径:没建会话
		live = true
	case sess != nil && cur == sess:
		live = true
	default:
		live = false // 占位已经不在表里:初始化做到一半连接断了
	}
	te.mu.Unlock()
	if !live {
		return refused(&proto.FileTransferReady{TransferID: init.TransferID}, proto.RefuseBusy, initAbandonedReason), false
	}
	switch abort {
	case "cancel":
		log.Printf("[xfer] 初始化 %s 做完,期间到了取消:不回 ready", init.TransferID)
		te.Cancel(init.TransferID) // 做完再取消:会话撤掉、.part 删掉
		return ready, false
	case "interrupt":
		log.Printf("[xfer] 初始化 %s 做完,期间到了中断:不回 ready", init.TransferID)
		te.Interrupt(init.TransferID) // 做完再中断:会话撤掉,.part 留着续传
		return ready, false
	}
	return ready, true
}

// initDead 这次初始化是不是已经作废:占位不在表里了。做完之前只有 CloseAll 会撤占位(Cancel / Interrupt 把话
// 留给 initAbort,空闲清扫跳过它)。
func (te *TransferEngine) initDead(placeholder *transferSession) bool {
	te.mu.Lock()
	defer te.mu.Unlock()
	return te.sessions[placeholder.id] != placeholder
}

// releaseClaimedPath 放掉占位会话占着的上传路径(初始化被拒 / 收手 / 快路径不建会话)。
func (te *TransferEngine) releaseClaimedPath(placeholder *transferSession) {
	te.mu.Lock()
	defer te.mu.Unlock()
	if placeholder.path != "" {
		delete(te.pathInUse, placeholder.heldKey)
		placeholder.path = ""
		placeholder.heldKey = ""
	}
}

// abandonInit 收手:初始化做到一半连接断了,这次不算数。关掉打开的文件、放掉路径占用,回一条「作废」的拒绝。
//
// 路径占到这一刻才放:CloseAll 撤占位时特意留着它——收手之前,重连后的新传输动不了正在被读的半截。
// 以前没有这一步(初始化在读循环里同步做,断线后照样登记会话、回 ready):死连接上留下一个没人管的会话,
// 它登记的路径也没在 pathInUse 里,同一文件能再起一次上传。
func (te *TransferEngine) abandonInit(placeholder *transferSession, f *os.File) proto.FileTransferReady {
	if f != nil {
		f.Close()
	}
	te.releaseClaimedPath(placeholder)
	log.Printf("[xfer] 初始化 %s 作废:连接已断开", placeholder.id)
	return refused(&proto.FileTransferReady{TransferID: placeholder.id}, proto.RefuseBusy, initAbandonedReason)
}

// dropPlaceholder 占位还在表里就撤掉,路径占用跟着放(初始化半路 panic 时留下的)。
func (te *TransferEngine) dropPlaceholder(placeholder *transferSession) {
	te.mu.Lock()
	defer te.mu.Unlock()
	if te.sessions[placeholder.id] != placeholder {
		return
	}
	delete(te.sessions, placeholder.id)
	if placeholder.path != "" {
		delete(te.pathInUse, placeholder.heldKey)
		placeholder.path = ""
		placeholder.heldKey = ""
	}
}

// refused 填一条拒绝:原因给人看,种类给 Relay 与直连监听定 HTTP 状态码(2026-12-24)。
// 以前只有原因,那两头一律按 403 回——CLI 把 403 当成「策略拦截」的终态退出码。
func refused(ready *proto.FileTransferReady, kind, reason string) proto.FileTransferReady {
	ready.Accepted = false
	ready.Reason = reason
	ready.Refuse = kind
	return *ready
}

// handleInitClaimed 占住 transferID 之后的准备动作:路径策略、续传、打开文件、登记会话。
// 建成的会话覆盖占位,经 sess 交回;没建成的(被拒 / 已满快路径 / 中途作废)sess 为 nil,占位由 finishInit 收尾时撤掉。
//
// 准备动作可能很久(重算半截),做的同时这条连接可能已经断了:占路径、算哈希的每一块之前、登记会话时都看一眼
// 占位还在不在(initDead),不在就收手(abandonInit)。登记那一关和查占位在同一段锁里——收手之后才断的,
// 会话由 CloseAll 撤;断了之后才登记的,不存在。
func (te *TransferEngine) handleInitClaimed(init proto.FileTransferInit, placeholder *transferSession) (ready proto.FileTransferReady, sess *transferSession) {
	ready = proto.FileTransferReady{TransferID: init.TransferID}
	abandoned := func() bool { return te.initDead(placeholder) }
	// B3 修复：路径穿越校验（upload 和 download 都校验）
	if te.policy != nil && te.policy.check != nil {
		if err := te.policy.check(init.Path); err != nil {
			return refused(&ready, proto.RefusePolicy, "路径策略拒绝: "+err.Error()), nil
		}
	}

	switch init.Direction {
	case "upload":
		// R1 修复:path 互斥。session map 以 transferID 为 key,但 .part 文件以 path 为 key。
		// CLI 重试换新 transferID 但相同 path,两个 session 同时 O_APPEND 同一 .part →
		// 数据双写。这里用 pathInUse 拒绝并发同 path——键是 pathKey(同一个文件的另一种写法也算同一条,2026-12-26)。
		// pathKey 会做 stat,不在锁里算。
		key := pathKey(init.Path)
		te.mu.Lock()
		if te.sessions[init.TransferID] != placeholder {
			te.mu.Unlock() // 已经断了:路径还没占,什么都不用放
			return refused(&ready, proto.RefuseBusy, initAbandonedReason), nil
		}
		if _, inUse := te.pathInUse[key]; inUse {
			te.mu.Unlock()
			log.Printf("[xfer] 拒绝并发同 path %s(被占用)", init.Path)
			return refused(&ready, proto.RefuseBusy, "该路径正在被另一个传输占用,请稍后重试"), nil
		}
		te.pathInUse[key] = init.Path
		placeholder.path = init.Path // 这条路径是占位会话占的:CloseAll 撤它时留着,收手 / 被拒时由它放
		placeholder.heldKey = key
		// 这一片所属的家族此刻有动静:孤儿清扫据此放过同一次上传里早已传完的分片(见 sweepOrphanParts)
		if family, ok := partFamily(filepath.Base(init.Path)); ok {
			te.noteLocked(&te.familySeen, family)
		}
		te.mu.Unlock()

		// 上传:检查 .part 文件是否存在(续传)
		partPath := init.Path + ".part"
		var resumeOffset int64 = 0
		if info, err := os.Stat(partPath); err == nil {
			resumeOffset = info.Size()
		}

		// 不带期望摘要的上传(网页控制台、CLI 的管道上传、SDK 的流式上传)没法核对已有的 .part 是不是这次的内容
		// (2026-12-25)。修前照样接着传:同一路径上一次传的是别的文件,这次的内容接在它后面——装上去的是拼接错的
		// 文件;与声明等大的走下面的已满快路径——旧文件整个被当成品;两种都报成功。这种上传不续传:半成品丢掉,从头收。
		if resumeOffset > 0 && init.SHA256 == "" {
			log.Printf("[xfer] 丢弃无法核对的 .part %s(%d 字节):这次上传没带期望摘要,不能续传", partPath, resumeOffset)
			discardPart(partPath)
			resumeOffset = 0
		}
		if resumeOffset > 0 {
			log.Printf("[xfer] 续传 %s: 从 offset=%d 继续", init.TransferID, resumeOffset)
		}

		// R2 修复:已满快路径。.part 已满(resumeOffset == init.Size)时,
		// 直接算 hash → 校验 → rename → 发 complete,不再等 sender 跳过全部字节 + 发 isLast。
		// 之前等 sender 走完整流程,跨网络时序脆弱(实测"跳过 10485760 字节"后间歇 500)。
		// 成功后 ready 带上 actualSHA256,handleTransferInit 据此直接发 complete(不建 session)。
		//
		// .part 比声明的大,不是这次上传的半成品(Agent 崩溃 / 断电前另一个更大的文件传到同一路径
		// 留下的):以前条件是 >=,没带期望摘要时会把整个旧文件改名成目标并报成功。丢弃、从头传。
		if init.Size > 0 && resumeOffset > init.Size {
			log.Printf("[xfer] 丢弃过大的 .part %s: %d > 声明 %d(不是这次上传的半成品)", partPath, resumeOffset, init.Size)
			discardPart(partPath)
			resumeOffset = 0
		}
		if init.Size > 0 && resumeOffset == init.Size {
			actualSHA, ok := te.tryCompleteFullPart(init, partPath, resumeOffset, abandoned)
			if !ok && abandoned() {
				return te.abandonInit(placeholder, nil), nil // 算到一半连接断了:.part 原样留着
			}
			if ok {
				te.releaseClaimedPath(placeholder) // 已满快路径不建 session,手动释放
				ready.Accepted = true
				ready.ResumeOffset = resumeOffset
				ready.Size = init.Size
				ready.Reason = "ALREADY_COMPLETE:" + actualSHA // 约定前缀,携带 SHA
				log.Printf("[xfer] 已满快路径 %s: .part=%d 直接完成 sha256=%s", init.TransferID, resumeOffset, actualSHA[:16])
				return ready, nil
			}
			// 快路径失败(hash 校验失败等):.part 已被清理,从头开始
			resumeOffset = 0
		}

		// 打开/创建 .part 文件(追加模式)
		f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			te.releaseClaimedPath(placeholder)
			return refused(&ready, proto.RefuseIO, "打开文件失败: "+err.Error()), nil
		}
		// 记下这是本进程自己写的半成品:孤儿清扫只删记过的 .part(用户自己的 *.part 文件不碰)
		te.mu.Lock()
		te.noteLocked(&te.ownedTemp, partPath)
		te.mu.Unlock()
		// P0-D2 修复:续传时重算已有 .part 前 resumeOffset 字节的 hash
		// 旧实现新建 hash 是空的,只算续传后追加部分 → SHA256 必然校验失败。
		// 现在把已有 .part 内容喂给 hash,使最终 Sum 覆盖完整文件。
		// 有哈希检查点就只补算检查点之后的那一截(2026-12-25,见 xferhashck.go):修前每次续传都从第 0 个字节算起,
		// 半截大了 Relay 等 ready 等不到(30 秒,回 504),再大 Agent 的读循环一直卡在这里、自己的看门狗把连接掐掉。
		// 读循环那一半 2026-12-26 修掉:这段计算在自己的协程里(HandleInitAsync),连接断了算到当前这一块就收手。
		// 只有带期望摘要的上传落检查点(这种上传才会续传);从头收的时候旧检查点一并清掉。
		h := sha256.New()
		checkpointed := init.SHA256 != ""
		ckPath := ""
		if checkpointed {
			ckPath = hashCheckpointPath(partPath)
		}
		if resumeOffset > 0 {
			startedAt, fedBefore := time.Now(), te.hashFed.Load()
			used, ferr := te.feedPartToHash(partPath, resumeOffset, h, checkpointed, abandoned)
			if errors.Is(ferr, errInitAbandoned) {
				return te.abandonInit(placeholder, f), nil // 算到一半连接断了:半截原样留着
			}
			if ferr == nil {
				if used {
					log.Printf("[xfer] 续传 %s: 哈希检查点可用,只补算了 %d 字节(%s)",
						init.TransferID, te.hashFed.Load()-fedBefore, time.Since(startedAt).Truncate(time.Millisecond))
				} else {
					log.Printf("[xfer] 续传 %s: 没有可用的哈希检查点,半截 %d 字节整个算了一遍(%s)",
						init.TransferID, resumeOffset, time.Since(startedAt).Truncate(time.Millisecond))
				}
			}
			if ferr != nil {
				log.Printf("[xfer] 续传 hash 初始化失败 %s: %v(从头开始)", init.TransferID, ferr)
				// hash 初始化失败:半截读不了,丢掉它从头开始
				f.Close()
				discardPart(partPath)
				f, err = os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
				if err != nil {
					te.releaseClaimedPath(placeholder)
					return refused(&ready, proto.RefuseIO, "重置续传文件失败: "+err.Error()), nil
				}
				h = sha256.New()
				resumeOffset = 0
			}
		} else {
			// 从头收:新半截的第一个字节还没写,旧检查点(如果有)说的是别的半截
			removeHashCheckpoint(partPath)
		}
		sess = &transferSession{
			id: init.TransferID, direction: "upload", path: init.Path, heldKey: placeholder.heldKey,
			file: f, total: init.Size, startTime: time.Now(), lastProg: time.Now(),
			expectedSHA256: init.SHA256,
			hash:           h, // C2/P0-D2:增量 hash(续传时已喂入已有部分)
			direct:         placeholder.direct,
			resumeBase:     resumeOffset,
			hashCkPath:     ckPath, // 不落检查点时是空串
			hashCkNext:     resumeOffset + hashCheckpointEvery,
		}
		te.mu.Lock()
		if te.sessions[init.TransferID] != placeholder {
			te.mu.Unlock()
			return te.abandonInit(placeholder, f), nil
		}
		te.sessions[init.TransferID] = sess
		te.mu.Unlock()
		ready.Accepted = true
		ready.ResumeOffset = resumeOffset
		log.Printf("[xfer] 上传会话 %s 就绪: path=%s resume=%d", init.TransferID, init.Path, resumeOffset)

	case "download":
		// 下载：打开源文件
		info, err := os.Stat(init.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return refused(&ready, proto.RefuseNotFound, "文件不存在: "+err.Error()), nil
			}
			return refused(&ready, proto.RefuseIO, "读取文件信息失败: "+err.Error()), nil
		}
		// R5+Q5:offset 边界检查。
		// offset 超过文件大小直接拒绝(用 >= 而非 >,offset==size 是空下载,静默成功易误导)。
		if init.Offset > 0 && init.Offset >= info.Size() {
			return refused(&ready, proto.RefuseInvalid,
				fmt.Sprintf("offset %d 超过或等于文件大小 %d(无数据可读)", init.Offset, info.Size())), nil
		}
		f, err := os.Open(init.Path)
		if err != nil {
			return refused(&ready, proto.RefuseIO, "打开文件失败: "+err.Error()), nil
		}
		// O3+R5:分片下载支持 + limit 收敛。
		// - Offset > 0 时 Seek 到指定偏移开始读
		// - limit > 0 时只读 limit 字节(Size 字段复用为本次长度),否则读到 EOF
		// - offset+limit 超过文件大小时,收敛 limit 到剩余可读长度
		var limit int64
		if init.Size > 0 {
			limit = init.Size
			// R5:offset+limit 超界时收敛,避免读到 EOF 返回不足
			if init.Offset+limit > info.Size() {
				limit = info.Size() - init.Offset
				if limit < 0 {
					limit = 0
				}
				// Q5:收敛到 0 说明 offset 已在文件末尾,拒绝而非静默返回空数据
				if limit == 0 {
					f.Close()
					return refused(&ready, proto.RefuseInvalid,
						fmt.Sprintf("offset %d + limit %d 越界(文件大小 %d),无可读数据", init.Offset, init.Size, info.Size())), nil
				}
				log.Printf("[xfer] limit 收敛 %s: offset=%d + limit=%d > size=%d → limit=%d",
					init.TransferID, init.Offset, init.Size, info.Size(), limit)
			}
		}
		if init.Offset > 0 {
			if _, err := f.Seek(init.Offset, 0); err != nil {
				f.Close()
				return refused(&ready, proto.RefuseIO, "Seek 失败: "+err.Error()), nil
			}
		}
		sess = &transferSession{
			id: init.TransferID, direction: "download", path: init.Path,
			file: f, total: info.Size(), limit: limit, startTime: time.Now(), lastProg: time.Now(),
			direct: placeholder.direct,
		}
		te.mu.Lock()
		if te.sessions[init.TransferID] != placeholder {
			te.mu.Unlock()
			return te.abandonInit(placeholder, f), nil
		}
		te.sessions[init.TransferID] = sess
		te.mu.Unlock()
		ready.Accepted = true
		ready.Size = info.Size()
		log.Printf("[xfer] 下载会话 %s 就绪: path=%s size=%d offset=%d limit=%d", init.TransferID, init.Path, info.Size(), init.Offset, limit)
	}

	return ready, sess
}

// feedExistingToHash 把 path 文件从 from 起的 n 字节喂给 hasher(用于续传 hash 初始化)。
// P0-D2 修复:续传时 hash 必须覆盖已有 .part 内容,否则最终 Sum 必然校验失败。
// 算了多少字节累加在 te.hashFed 上(测试据此看续传前重算了多少)。
// ckpt 不是 nil 的时候,每算满 hashCheckpointEvery 字节调一次(参数是算到了文件的第几个字节)——用来落哈希检查点;
// 写不写得出检查点不影响这里的结果。
// abandoned 不是 nil 的时候,每块之前问一次;它说作废了就立刻回 errInitAbandoned(这一块不读不算)。
func (te *TransferEngine) feedExistingToHash(path string, from, n int64, h hash.Hash, ckpt func(offset int64), abandoned func() bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if from > 0 {
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			return err
		}
	}
	buf := Get64K()
	defer Put64K(buf)
	var read int64
	next := from + hashCheckpointEvery
	for read < n {
		if abandoned != nil && abandoned() {
			return errInitAbandoned
		}
		if te.feedFail != nil {
			if err := te.feedFail(from + read); err != nil {
				return err
			}
		}
		want := int64(len(buf))
		if read+want > n {
			want = n - read
		}
		nr, err := f.Read(buf[:want])
		if nr > 0 {
			h.Write(buf[:nr])
			read += int64(nr)
			te.hashFed.Add(int64(nr))
			if ckpt != nil && from+read >= next {
				ckpt(from + read)
				next += hashCheckpointEvery
			}
		}
		if err != nil {
			if err == io.EOF && read == n {
				break // 正好读完
			}
			return err
		}
	}
	return nil
}

// ReceiveUploadData 接收上传的二进制数据帧,写入文件 + SHA256。
// 由 recvLoop 在收到 MessageBinary 时调用。
//
// P0-D1 修复:整个函数体在 sess.mu.Lock 内串行执行,
// 保证 file.Write + hash.Write + bytesDone 的顺序一致(多 goroutine 并发调用时)。
//
// 返回 false = 会话已经不在(超时清扫 / 取消 / 前一段数据已经出了终态),或者它还在初始化、文件还没打开
// (2026-12-26):这一段什么都没写,
// 也没有发终态——调用方别接着喂、干等终态(2026-12-24)。
func (te *TransferEngine) ReceiveUploadData(transferID string, data []byte, isLast bool, progressCb func(proto.FileTransferProgress), completeCb func(proto.FileTransferComplete)) bool {
	te.mu.Lock()
	sess, ok := te.sessions[transferID]
	te.mu.Unlock()
	if !ok || sess.direction == "init" {
		// 会话不在,或者只是「初始化中」的占位(文件还没打开):ready 都没回,这帧数据来早了。
		// 占位的 file 是 nil——不拦的话 os.File 对 nil 写回 invalid argument,被当成写失败:发一条终态、
		// 撤掉还在初始化的占位。当作会话不在,什么都不写。
		return false
	}

	// P0-D1:per-session 锁,串行化写文件+hash+计数
	sess.mu.Lock()
	defer sess.mu.Unlock()

	// A7 修复:写入前检查累计大小不超限
	if sess.total > 0 && sess.bytesDone+int64(len(data)) > sess.total*2 {
		te.completeUpload(transferID, false, sess.bytesDone, "上传数据超过声明大小的 2 倍,拒绝", completeCb)
		return true
	}
	// 写入文件 + C2 增量 hash
	n, err := sess.file.Write(data)
	if err != nil {
		te.completeUpload(transferID, false, 0, "写文件失败: "+err.Error(), completeCb)
		return true
	}
	if sess.hash != nil {
		sess.hash.Write(data[:n]) // C2:流过即算,不再重读
	}
	sess.bytesDone += int64(n)
	sess.maybeCheckpoint()

	// 进度上报(500ms 限流)
	now := time.Now()
	if now.Sub(sess.lastProg) > 500*time.Millisecond || isLast {
		sess.lastProg = now
		prog := te.makeProgress(sess)
		progressCb(prog)
	}

	if isLast {
		// C2:直接用增量 hash 的结果(不再重读文件)
		sess.file.Close()
		partPath := sess.path + ".part"
		var hashHex string
		if sess.hash != nil {
			hashHex = hex.EncodeToString(sess.hash.Sum(nil))
		} else {
			// 降级:重读文件算 hash
			hashHex = te.computeFileHash(partPath)
		}
		if hashHex == "" {
			te.completeUpload(transferID, false, sess.bytesDone, "SHA256 计算失败", completeCb)
			return true
		}
		// M8:双边校验——比对 Console 预算的摘要
		if sess.expectedSHA256 != "" && hashHex != sess.expectedSHA256 {
			os.Remove(partPath)
			te.completeUpload(transferID, false, sess.bytesDone,
				fmt.Sprintf("SHA256 校验失败: 期望 %s 实际 %s", shortHash(sess.expectedSHA256), shortHash(hashHex)), completeCb)
			return true
		}
		if err := os.Rename(partPath, sess.path); err != nil {
			te.completeUpload(transferID, false, sess.bytesDone, "重命名失败: "+err.Error(), completeCb)
			return true
		}
		te.completeUpload(transferID, true, sess.bytesDone, hashHex, completeCb)
	}
	return true
}

// completeUpload 完成上传会话。失败时清理 .part 文件（M1 修复）。
// R1 修复:统一释放 pathInUse(所有 upload 出口的汇聚点)。
func (te *TransferEngine) completeUpload(id string, success bool, bytes int64, hashOrError string, cb func(proto.FileTransferComplete)) {
	te.mu.Lock()
	sess, hadSession := te.sessions[id]
	delete(te.sessions, id)
	if hadSession && sess.path != "" {
		te.releaseSessionPathLocked(sess)       // R1:释放 path 占用(只有占过的才放)
		delete(te.ownedTemp, sess.path+".part") // 半成品已改名或已删除:不再是自己写过的在途文件
	}
	te.mu.Unlock()
	if hadSession && sess.direction == "upload" {
		// 半成品已经改名(成功)或马上删除(失败):它的哈希检查点跟着走
		removeHashCheckpoint(sess.path + ".part")
	}
	if !success && hadSession {
		// M1 修复：上传失败删 .part 文件，防磁盘泄漏
		partPath := sess.path + ".part"
		os.Remove(partPath)
		if sess.file != nil {
			sess.file.Close()
		}
	}
	if success {
		cb(proto.FileTransferComplete{TransferID: id, Success: true, SHA256Actual: hashOrError, Bytes: bytes})
		// Q4:累加成功计数(只对真正的成功传输计数,非 ALREADY_COMPLETE 快路径)
		if hashOrError != "" && len(hashOrError) >= 32 { // sha256 hex 才算真正完成
			te.uploadBytes.Add(bytes)
			te.uploadCount.Add(1)
		}
		log.Printf("[xfer] 上传完成 %s: %d bytes sha256=%s", id, bytes, hashOrError[:16])
	} else {
		cb(proto.FileTransferComplete{TransferID: id, Success: false, Bytes: bytes, Error: hashOrError})
		te.failedCount.Add(1) // Q4:失败计数
		log.Printf("[xfer] 上传失败 %s: %s", id, hashOrError)
	}
}

// SendDownloadData 发送下载的二进制数据帧（Agent→Relay）。
// writeFrame 由调用方注入:主连接直写(Phase2 前)或数据面池轮转(Phase2),
// 携带完整二进制帧(含 BuildBinaryFrame 包装),流式不全载入内存。
func (te *TransferEngine) SendDownloadData(ctx context.Context, writeFrame func(context.Context, []byte) error, transferID string, progressCb func(proto.FileTransferProgress), completeCb func(proto.FileTransferComplete)) {
	writeChunk := func(data []byte) error {
		writeCtx, writeCancel := context.WithTimeout(ctx, 15*time.Second) // 弱网:下载写 deadline
		defer writeCancel()
		// 构造二进制帧：[transferID_len u8][transferID][isLast u8][data]
		frame := proto.BuildBinaryFrame(transferID, false, data)
		return writeFrame(writeCtx, frame)
	}
	finalize := func() error {
		// H-5:isLast 写错检查(WS 半坏时原 ignoring 让对端悬挂至 30 分钟 ctx 超时)
		frame := proto.BuildBinaryFrame(transferID, true, nil)
		return writeFrame(ctx, frame)
	}
	te.streamDownload(ctx, transferID, writeChunk, finalize, progressCb, completeCb)
}

// streamDownload 下载流核心:读文件 → 限速 → writeChunk → 增量 SHA256 → finalize → 终态回调。
// WS 中继路径(SendDownloadData)与 Phase 1 直连 HTTP 路径共用,
// 保证限速(P2-12)/分片 limit/进度限流/下载计数两条路径语义一致。
// finalize 在全部数据写完且无错误时调用一次(WS:isLast 空帧;直连:可为 nil)。
func (te *TransferEngine) streamDownload(ctx context.Context, transferID string,
	writeChunk func(data []byte) error, finalize func() error,
	progressCb func(proto.FileTransferProgress), completeCb func(proto.FileTransferComplete)) {
	te.mu.Lock()
	sess, ok := te.sessions[transferID]
	if ok {
		sess.streaming = true // 空闲清扫不碰它:这条流自己会收尾(EOF / 写失败 / 取消)
	}
	te.mu.Unlock()
	if !ok {
		completeCb(proto.FileTransferComplete{TransferID: transferID, Success: false, Error: "会话不存在"})
		return
	}
	defer func() {
		sess.file.Close()
		te.mu.Lock()
		sess.streaming = false
		te.mu.Unlock()
	}()
	// 失败也当场撤会话(2026-12-24)。以前失败路径不撤:文件已关的死会话留在表里等空闲清扫,
	// 期间同一个 ID 再 init 被拒。
	fail := func(msg string) {
		te.dropSession(transferID, sess)
		completeCb(proto.FileTransferComplete{TransferID: transferID, Success: false, Error: msg, Bytes: sess.bytesDone})
	}

	// SHA256 增量
	h := sha256.New()
	buf := Get256K() // H1:pool 复用
	defer Put256K(buf)
	// O3:分片模式 limit > 0 时,只读到 limit 字节就停(而非文件 EOF)
	for sess.limit <= 0 || sess.bytesDone < sess.limit {
		n, err := sess.file.Read(buf)
		if n > 0 {
			// 分片模式:最后一帧可能超过 limit,截断
			if sess.limit > 0 && sess.bytesDone+int64(n) > sess.limit {
				n = int(sess.limit - sess.bytesDone)
			}
			h.Write(buf[:n])
			te.mu.Lock()
			limiter := te.sendLimiter
			te.mu.Unlock()
			limiter.Wait(ctx, n)  // P2-12:发送前节流,保护心跳 WS 的上行带宽
			if ctx.Err() != nil { // 取消了就别再往下发(限速等待会因取消提前返回)
				fail("已取消: " + ctx.Err().Error())
				return
			}
			if wErr := writeChunk(buf[:n]); wErr != nil {
				fail("写失败: " + wErr.Error())
				return
			}
			sess.bytesDone += int64(n)
			// 进度限流
			now := time.Now()
			if now.Sub(sess.lastProg) > 500*time.Millisecond {
				sess.lastProg = now
				progressCb(te.makeProgress(sess))
			}
		}
		// 分片模式:达到 limit 不算 EOF 错误,正常结束
		if sess.limit > 0 && sess.bytesDone >= sess.limit {
			break
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			fail("读文件失败: " + err.Error())
			return
		}
	}

	if finalize != nil {
		if writeErr := finalize(); writeErr != nil {
			fail("isLast 帧写失败: " + writeErr.Error())
			return
		}
	}

	hash := hex.EncodeToString(h.Sum(nil))
	te.dropSession(transferID, sess)
	completeCb(proto.FileTransferComplete{TransferID: transferID, Success: true, SHA256Actual: hash, Bytes: sess.bytesDone})
	te.downloadBytes.Add(sess.bytesDone) // Q4:下载字节计数
	te.downloadCount.Add(1)              // Q4:下载次数计数
	log.Printf("[xfer] 下载完成 %s: %d bytes sha256=%s", transferID, sess.bytesDone, hash[:16])
}

// dropSession 撤掉一个会话,顺带放掉它占着的上传路径。表里已经不是它了(被取消过、ID 又被
// 别人用上)就不动。
func (te *TransferEngine) dropSession(transferID string, sess *transferSession) {
	te.mu.Lock()
	if te.sessions[transferID] == sess {
		delete(te.sessions, transferID)
		te.releaseSessionPathLocked(sess)
	}
	te.mu.Unlock()
}

// Interrupt 客户端的数据流断了:放掉会话,留下已收到的 .part。
// 收到的部分是完整文件的前缀,下一次 init 从这里续;「取消」(Cancel)才删 .part。
func (te *TransferEngine) Interrupt(transferID string) {
	te.mu.Lock()
	sess, ok := te.sessions[transferID]
	if ok && sess.direction == "init" {
		sess.initAbort = "interrupt" // 还在初始化:记下,做完再照办。占位留着,同一个 ID 的另一次初始化挤不进来
		te.mu.Unlock()
		log.Printf("[xfer] %s 还在初始化,中断留到它做完", transferID)
		return
	}
	if ok {
		delete(te.sessions, transferID)
		te.releaseSessionPathLocked(sess) // R1:释放 path 占用(只有占过的才放)
	}
	te.mu.Unlock()
	if !ok {
		return
	}
	sess.mu.Lock() // 有一笔正在写的话等它写完
	if sess.file != nil {
		sess.file.Close()
	}
	sess.mu.Unlock()
	log.Printf("[xfer] 中断 %s(已收到的部分留着续传)", transferID)
}

// Cancel 取消传输。
// P2 修复:upload 会话取消时删除 .part 文件,防磁盘垃圾 + 防同 ID 重试基于废数据续传。
func (te *TransferEngine) Cancel(transferID string) {
	te.mu.Lock()
	sess, ok := te.sessions[transferID]
	if ok && sess.direction == "init" {
		sess.initAbort = "cancel" // 还在初始化:记下,做完再照办。占位留着,同一个 ID 的另一次初始化挤不进来
		te.mu.Unlock()
		log.Printf("[xfer] 取消 %s(还在初始化,留到它做完)", transferID)
		return
	}
	if ok {
		delete(te.sessions, transferID)
		te.releaseSessionPathLocked(sess) // R1:释放 path 占用(只有占过的才放)
	}
	te.mu.Unlock()
	if ok {
		if sess.file != nil {
			sess.file.Close()
		}
		// upload 取消删 .part,防残留垃圾 + 防续传基于废数据
		if sess.direction == "upload" {
			os.Remove(sess.path + ".part")
			removeHashCheckpoint(sess.path + ".part")
		}
	}
	log.Printf("[xfer] 取消 %s", transferID)
}

// CloseAll 关闭所有中继会话（连接断开时）。
// 直连会话不在此列(2026-12-24):它们的数据走 xfer_listen、不经过这条连接。以前是一起关——
// 控制通道重连一下,局域网里正在传的那一条跟着失败;它们占着的路径也一起被清空。
//
// 还在初始化的占位会话(2026-12-26)照撤——连接都没了,它的 ready 没处发;但它在读的半截所在的路径先占着,
// 等它自己收手时放(abandonInit)。这会儿就放的话,重连后的新传输马上能来动同一个 .part。
func (te *TransferEngine) CloseAll() {
	te.mu.Lock()
	kept := make(map[string]*transferSession)
	keptPaths := make(map[string]string)
	var ids []string
	for id, s := range te.sessions {
		if s.direct {
			kept[id] = s
			if sessionHoldsPath(s) {
				keptPaths[s.heldKey] = s.path // 直连的上传(和初始化中的占位)占着的路径照旧留着;下载不占路径,别替它记上
			}
			continue
		}
		if s.file != nil {
			s.file.Close()
		}
		if s.direction == "init" && s.path != "" {
			keptPaths[s.heldKey] = s.path
		}
		ids = append(ids, id)
	}
	te.sessions = kept
	te.pathInUse = keptPaths // R1:只清掉关掉的那些会话占的路径
	te.mu.Unlock()
	if len(ids) > 0 {
		log.Printf("[xfer] 关闭 %d 个传输会话", len(ids))
	}
}

// sweepIdleSessions 清理空闲超时的传输会话(Phase1 直连 begin 后 data 永不到达的
// pathInUse 泄漏兜底:客户端崩溃/断网时 session 持 path 占用,后续同路径传输被
// "路径被占用"永久拒绝)。活动会话每 500ms 刷新 lastProg,不受影响。
// 正在发的下载也不受影响(2026-12-24):进度回调 500ms 才发一次,慢链路上两块之间可以隔很久,
// 按上一次进度的时刻算会把它当空闲掐掉;这类会话自己会收尾。
// 「初始化中」的占位也不碰(2026-12-26):它还没有进度可记,占着的路径要等初始化自己收手时放——这里撤掉它,
// 那条路径就没人放了;初始化做完也会发现自己被撤、白白作废。
func (te *TransferEngine) sweepIdleSessions(threshold time.Duration) int {
	te.mu.Lock()
	var freed []string
	for id, s := range te.sessions {
		if s.streaming || s.direction == "init" {
			continue
		}
		if time.Since(s.lastProg) > threshold {
			if s.file != nil {
				s.file.Close()
			}
			te.releaseSessionPathLocked(s)
			delete(te.sessions, id)
			freed = append(freed, id)
		}
	}
	te.mu.Unlock()
	if len(freed) > 0 {
		log.Printf("[xfer] 清理 %d 个空闲超时会话(阈值 %s): %v", len(freed), threshold, freed)
	}
	return len(freed)
}

// 清扫的节奏(测试里调短)。
var (
	orphanSweepEvery = 30 * time.Minute // 孤儿分片:每 30 分钟扫一轮
	idleSweepEvery   = 30 * time.Second // 空闲会话:每 30 秒扫一轮
	idleSessionAfter = 2 * time.Minute  // 会话多久没有进展算空闲
	orphanPartAge    = 2 * time.Hour    // 分片文件多久没人动算孤儿
)

// SweepOrphanPartsLoop 进程级的两样周期清扫:
//   - 孤儿分片(S3:防磁盘泄漏)——CLI 分片上传崩溃/网络断时,.ftpartNN 残留无清理,长期堆积占满磁盘。
//     策略:mtime > 2 小时 且 path 不在 pathInUse 中(非活跃传输)的 *.ftpart* 删除。
//   - 空闲会话——各自按自己的节奏跑(2026-12-24)。以前空闲清扫挂在 30 分钟一轮的孤儿分片扫描上,
//     阈值写着 2 分钟,实际要等 30 ~ 60 分钟:直连 begin 之后客户端崩了,它占着的上传路径
//     这段时间里一直拒掉同一文件的后续上传。
func (te *TransferEngine) SweepOrphanPartsLoop(ctx context.Context) {
	orphanTicker := time.NewTicker(orphanSweepEvery)
	idleTicker := time.NewTicker(idleSweepEvery)
	defer func() {
		orphanTicker.Stop()
		idleTicker.Stop()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-orphanTicker.C:
			te.sweepOrphanParts(orphanPartAge)
		case <-idleTicker.C:
			te.sweepIdleSessions(idleSessionAfter)
		}
	}
}

// noteLocked 记一笔「这个键此刻有动静」(调用方持 te.mu;map 没建过就现建)。
func (te *TransferEngine) noteLocked(m *map[string]time.Time, key string) {
	if *m == nil {
		*m = make(map[string]time.Time)
	}
	(*m)[key] = time.Now()
}

// partFamily 认出分片文件的名字——<基名>.ftpart<序号> 或它的临时名 <基名>.ftpart<序号>.part,返回基名;
// 别的都不算(用户自己的文件里碰巧带 .ftpart 的)。序号取名字里最后一个 .ftpart 之后的那一段。
func partFamily(name string) (string, bool) {
	i := strings.LastIndex(name, ".ftpart")
	if i < 0 {
		return "", false
	}
	digits := strings.TrimSuffix(name[i+len(".ftpart"):], ".part")
	if digits == "" {
		return "", false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return name[:i], true
}

// ownsTemp fullPath 是不是本进程自己写过的 .part。Windows 的路径不分大小写,两边的写法可能不同。
func ownsTemp(owned map[string]struct{}, fullPath string) bool {
	if _, ok := owned[fullPath]; ok {
		return true
	}
	if runtime.GOOS != "windows" {
		return false
	}
	for p := range owned {
		if strings.EqualFold(p, fullPath) {
			return true
		}
	}
	return false
}

// sweepOrphanParts 执行一次扫描清理(可独立测试)。
//
// 删的是「放了超过 threshold 没人动」的孤儿:真没人要的分片,和 Agent 自己写了头、客户端走了的 .part 半成品。
// 三样不碰(2026-12-25。修前只要名字含 .ftpart 或以 .part 结尾、放了 2 小时就删):
//   - 同一次上传里早已传完的分片:家族里最近有分片开始接收(在传、刚传完、合并 / 列分片 / 重试退避那一段),
//     早期的分片已经不是活跃传输的路径,却是合并要用的——总时长超过 2 小时的上传修前到这里就被拆了,
//     合并报「分片不全」,重试也传不完;
//   - 名字不像分片的(没有 .ftpart<序号> 这一段):用户自己的文件;
//   - 以 .part 结尾、却不是本进程自己写过的:workspace 是相对路径上传的默认落点,用户的 *.part 文件不碰。
//     代价是 Agent 重启之前留下的半成品不再被清(下一回同一路径的上传会接着用或截掉它)。
func (te *TransferEngine) sweepOrphanParts(threshold time.Duration) {
	ws := te.workspace
	if ws == "" {
		return
	}
	entries, err := os.ReadDir(ws)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-threshold)
	// 活跃 path、各家族最近一次有动静的时刻、自己写过的 .part,在同一把锁下取快照
	te.mu.Lock()
	// pathInUse 的值是占路径的那条上传写出来的原始路径(键是规范键,Windows 上是小写的,拿来和目录里的文件名比对会对不上)
	activePaths := make(map[string]struct{}, len(te.pathInUse))
	for _, p := range te.pathInUse {
		activePaths[p] = struct{}{}
	}
	for family, seen := range te.familySeen {
		if !seen.After(cutoff) {
			// 这个家族早就不动静了:记录清掉,它的旧分片从此是可清的孤儿
			delete(te.familySeen, family)
		}
	}
	for p, at := range te.ownedTemp {
		if time.Since(at) > 24*time.Hour {
			delete(te.ownedTemp, p) // 记录只留一天,免得长跑的进程越攒越多
		}
	}
	familySeen := make(map[string]time.Time, len(te.familySeen))
	for family, seen := range te.familySeen {
		familySeen[family] = seen
	}
	owned := make(map[string]struct{}, len(te.ownedTemp))
	for p := range te.ownedTemp {
		owned[p] = struct{}{}
	}
	te.mu.Unlock()

	removed, removedTemps := 0, []string{}
	for _, e := range entries {
		name := e.Name()
		family, isPart := partFamily(name)
		if !isPart && !strings.HasSuffix(name, ".part") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(cutoff) {
			continue // 未过期
		}
		fullPath := filepath.Join(ws, name)
		if isPart {
			if seen, ok := familySeen[family]; ok && seen.After(cutoff) {
				continue // 同一次上传还在进行、或刚结束不到 threshold 这么久
			}
		} else if !ownsTemp(owned, fullPath) {
			continue // 不是本进程自己写的 .part:用户的文件
		}
		// 排除活跃传输的 path(分片名是 path 的前缀)
		busy := false
		for ap := range activePaths {
			if strings.HasPrefix(name, filepath.Base(ap)) {
				busy = true
				break
			}
		}
		if busy {
			continue
		}
		if err := os.Remove(fullPath); err == nil {
			removed++
			if !isPart {
				removedTemps = append(removedTemps, fullPath)
				removeHashCheckpoint(fullPath) // 半成品的哈希检查点跟着它走
			}
		}
	}
	if len(removedTemps) > 0 {
		te.mu.Lock()
		for _, p := range removedTemps {
			delete(te.ownedTemp, p)
		}
		te.mu.Unlock()
	}
	if removed > 0 {
		log.Printf("[xfer] 孤儿分片清理: 删除 %d 个(阈值 %s)", removed, threshold)
	}
}

// makeProgress 构造进度（含速度估算）。
func (te *TransferEngine) makeProgress(sess *transferSession) proto.FileTransferProgress {
	elapsed := time.Since(sess.startTime).Seconds()
	var speed int64
	if elapsed > 0 {
		speed = int64(float64(sess.bytesDone) / elapsed)
	}
	pct := 0
	if sess.total > 0 {
		pct = int(sess.bytesDone * 100 / sess.total)
	}
	return proto.FileTransferProgress{
		TransferID: sess.id, BytesDone: sess.bytesDone,
		Total: sess.total, Percent: pct, SpeedBps: speed,
	}
}

// computeFileHash 计算文件的 SHA256。
func (te *TransferEngine) computeFileHash(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil { // M3 修复：不忽略错误
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}
