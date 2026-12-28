package main

// xferOutcome 一次文件传输的结局。file upload / download 各有整文件、直连、分片三条路,文本模式的提示
// 由各条路径自己打;JSON 模式下 cmdFile 把它输出成一份 JSON——stdout 上不带进度和提示
// (2026-12-26,第五轮第三十二批:修前这两条命令在 JSON 模式下没有任何 JSON)。
type xferOutcome struct {
	Direction      string `json:"direction"` // upload / download
	Mode           string `json:"mode"`      // relay(整文件经 Relay)/ direct(直连 Agent)/ chunked(分片)
	AgentID        string `json:"agent_id"`
	RemotePath     string `json:"remote_path"`
	LocalPath      string `json:"local_path,omitempty"`
	Bytes          int64  `json:"bytes"`                    // 文件大小(直连续传时含跳过的部分)
	SHA256         string `json:"sha256,omitempty"`         // 另一端报告的整文件 SHA256(没有就是空)
	SHA256Verified bool   `json:"sha256_verified"`          // 两头都算了、比对一致
	ResumedChunks  int    `json:"resumed_chunks,omitempty"` // 分片模式:断点续传跳过的片数
}

// lastXfer 最近一次成功的传输。cmdFile 每次开头清空,命令成功返回后在 JSON 模式下输出。
var lastXfer xferOutcome
