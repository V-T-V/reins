package main

// 哈希检查点(2026-12-25,第五轮第十九批)。
//
// 续传时 Agent 要把已有的 .part 读一遍喂给 SHA-256,算出来的才是整文件的摘要。半截大了这一遍很贵:
// 这台机器上 934 MB/s,28GiB 就要 30 秒——Relay 等 ready 只等 30 秒,回 504;再大到 45 秒以上,Agent 的读循环
// 一直卡在算哈希上、不收包,自己的看门狗把连接掐掉(真机实测 48GiB 算了 60 秒)。
//
// 做法:带期望摘要的上传每写满 hashCheckpointEvery 字节,把哈希的中间状态连同「算到了第几个字节」存到
// <目标>.part.hashck(写临时文件再改名,不会留下一半)。续传时状态还在、位置不超过半截的长度,就只补算它之后
// 的那一截。检查点跟着 .part 走:.part 被改名、删除、截短的时候一起删;中断(留着 .part 续传)时一起留。
//
// 检查点错了(文件损坏、手工改过)最坏的结果是整文件摘要对不上——上传报校验失败、.part 删掉从头传;
// 不会让错文件通过校验。不带期望摘要的上传不落检查点(这种上传不续传,第十七批)。

import (
	"encoding"
	"encoding/json"
	"hash"
	"log"
	"os"
)

// hashCheckpointEvery 每写多少字节落一次哈希检查点;测试里调小。
var hashCheckpointEvery = int64(64 << 20) //nolint:gochecknoglobals // 测试要调小

// hashCheckpointPath 半成品的检查点文件名。
func hashCheckpointPath(partPath string) string { return partPath + ".hashck" }

// hashCheckpoint 检查点文件的内容。State 是 hasher 的中间状态(hash.MarshalBinary)。
type hashCheckpoint struct {
	V      int    `json:"v"`
	Offset int64  `json:"offset"`
	State  []byte `json:"state"`
}

// writeHashCheckpoint 把 hasher 在 offset 处的中间状态写到 ckPath(检查点文件的全名,见 hashCheckpointPath)。
// 先写临时文件再改名:写到一半断电、被杀,留下的是上一份完整的检查点(或者临时文件,下一次写会盖掉它)。
func writeHashCheckpoint(ckPath string, offset int64, h hash.Hash) error {
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(hashCheckpoint{V: 1, Offset: offset, State: state})
	if err != nil {
		return err
	}
	if err := os.WriteFile(ckPath+".tmp", raw, 0644); err != nil {
		return err
	}
	return os.Rename(ckPath+".tmp", ckPath)
}

// loadHashCheckpoint 把检查点里的状态装进 hasher,返回它算到了第几个字节。
// 没有、读不了、版本不认识、位置超过了半截的长度、状态装不进去——都返回 false(hasher 原样不动,调用方从头算)。
func loadHashCheckpoint(partPath string, partSize int64, h hash.Hash) (int64, bool) {
	raw, err := os.ReadFile(hashCheckpointPath(partPath))
	if err != nil {
		return 0, false
	}
	var ck hashCheckpoint
	if json.Unmarshal(raw, &ck) != nil || ck.V != 1 || ck.Offset <= 0 || ck.Offset > partSize {
		return 0, false
	}
	// sha256 的 UnmarshalBinary 先核长度、长度不对原样返回错误,之后才改状态:装不进去时 hasher 没被动过
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(ck.State); err != nil {
		return 0, false
	}
	return ck.Offset, true
}

// removeHashCheckpoint 删掉半成品的检查点与它的临时文件(半成品已经改名 / 删除 / 截短,检查点对不上它了)。
func removeHashCheckpoint(partPath string) {
	os.Remove(hashCheckpointPath(partPath))
	os.Remove(hashCheckpointPath(partPath) + ".tmp")
}

// discardPart 丢掉半成品:删除它,连同它的哈希检查点。半成品确定不是这次上传的(没法核对 / 比声明的还大 /
// 读不了)的时候用——调用方随后从头收。
func discardPart(partPath string) {
	os.Remove(partPath)
	removeHashCheckpoint(partPath)
}

// maybeCheckpoint 带期望摘要的上传写满一个间隔就落一次哈希检查点。调用方持 sess.mu:这一刻 hasher
// 恰好算到了文件的 resumeBase+bytesDone 处。写不了只记日志——下一次续传多算一截,不影响正确性。
func (sess *transferSession) maybeCheckpoint() {
	if sess.hashCkPath == "" || sess.hash == nil {
		return
	}
	off := sess.resumeBase + sess.bytesDone
	if off < sess.hashCkNext {
		return
	}
	if err := writeHashCheckpoint(sess.hashCkPath, off, sess.hash); err != nil {
		log.Printf("[xfer] 哈希检查点写不了 %s(offset=%d): %v(下次续传要多算一截)", sess.hashCkPath, off, err)
	}
	sess.hashCkNext = off + hashCheckpointEvery
}

// feedPartToHash 把半截的前 n 字节喂进 hasher:有可用的检查点就只补算检查点之后的那一截,否则从头算。
// writeCheckpoints 时边算边落检查点,算完把检查点挪到半截的末尾(下一次续传不用补算)。
// 返回这一次是否用上了检查点。检查点写不了只记日志——下一次续传多算一截,不影响这里算出来的摘要。
// abandoned 不是 nil 的时候算哈希的每一块之前问一次(初始化作废了就回 errInitAbandoned,见 feedExistingToHash)。
func (te *TransferEngine) feedPartToHash(partPath string, n int64, h hash.Hash, writeCheckpoints bool, abandoned func() bool) (bool, error) {
	from, used := loadHashCheckpoint(partPath, n, h)
	if !used {
		from = 0
	}
	noop := func(int64) {}
	ckpt := noop
	if writeCheckpoints {
		ckPath := hashCheckpointPath(partPath)
		ckpt = func(off int64) {
			if err := writeHashCheckpoint(ckPath, off, h); err != nil {
				log.Printf("[xfer] 哈希检查点写不了 %s(offset=%d): %v(下次续传要多算一截)", ckPath, off, err)
			}
		}
	}
	if err := te.feedExistingToHash(partPath, from, n-from, h, ckpt, abandoned); err != nil {
		return used, err
	}
	if writeCheckpoints && n > 0 {
		ckpt(n)
	}
	return used, nil
}
