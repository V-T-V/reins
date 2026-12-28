package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestParseSize 验证带单位大小解析。
func TestParseSize(t *testing.T) {
	tests := []struct {
		input string
		want  int64
	}{
		{"1024", 1024},
		{"1k", 1024},
		{"1K", 1024},
		{"1m", 1024 * 1024},
		{"10M", 10 * 1024 * 1024},
		{"1g", 1024 * 1024 * 1024},
		{"2G", 2 * 1024 * 1024 * 1024},
	}
	for _, tt := range tests {
		got, err := parseSize(tt.input)
		if err != nil {
			t.Errorf("parseSize(%q) 报错: %v", tt.input, err)
			continue
		}
		if got != tt.want {
			t.Errorf("parseSize(%q) = %d, want %d", tt.input, got, tt.want)
		}
	}
	// 无效应报错
	if _, err := parseSize("abc"); err == nil {
		t.Error("parseSize(abc) 应报错")
	}
	if _, err := parseSize(""); err == nil {
		t.Error("parseSize(空) 应报错")
	}
}

// file upload / download 的参数解析:单独的 "-" 是位置参数(管道),-a=x 与 --flag=x 两种写法都认,
// flag 写在任意位置。
func TestFileArgsPositions(t *testing.T) {
	origCS, origConc, origRetry := chunkSizeArg, concurrencyArg, chunkMaxRetryArg
	t.Cleanup(func() { chunkSizeArg, concurrencyArg, chunkMaxRetryArg = origCS, origConc, origRetry })
	usage := "用法"
	for _, c := range []struct {
		args        []string
		agent, a, b string
	}{
		{[]string{"local", "remote", "-a", "ag"}, "ag", "local", "remote"},
		{[]string{"-a=ag", "local", "remote"}, "ag", "local", "remote"},
		{[]string{"--concurrency", "2", "-", "-"}, "", "-", "-"},
		{[]string{"-a", "ag", "-", "-", "--chunk-size=5M"}, "ag", "-", "-"},
		{[]string{"local", "-a", "ag", "--chunk-retry", "9", "remote"}, "ag", "local", "remote"},
	} {
		_, agent, a, b, err := fileArgs(config{}, c.args, usage)
		if err != nil {
			t.Errorf("fileArgs(%v) 不该报错: %v", c.args, err)
			continue
		}
		if agent != c.agent || a != c.a || b != c.b {
			t.Errorf("fileArgs(%v) = (%q,%q,%q), want (%q,%q,%q)", c.args, agent, a, b, c.agent, c.a, c.b)
		}
	}
	if concurrencyArg != 9 && chunkMaxRetryArg != 9 {
		t.Errorf("flag 应生效: concurrency=%d retry=%d", concurrencyArg, chunkMaxRetryArg)
	}
	if _, _, _, _, err := fileArgs(config{}, []string{"-a"}, usage); err == nil || !strings.Contains(err.Error(), "需要一个值") {
		t.Errorf("-a 在末尾没有值应报错,实际 %v", err)
	}
	dir := t.TempDir()
	if _, _, local, _, err := fileArgs(config{}, []string{"-a", "ag", filepath.Join(dir, "in.bin"), "remote.bin"}, usage); err != nil || local != filepath.Join(dir, "in.bin") {
		t.Errorf("本地路径原样保留: %q %v", local, err)
	}
	// 多出来的位置参数要点名是哪一个;少一个要说清需要哪两个
	if _, _, _, _, err := fileArgs(config{}, []string{"a.bin", "b.bin", "c.bin", "-a", "ag"}, usage); err == nil || !strings.Contains(err.Error(), "多余的是: c.bin") {
		t.Errorf("多出来的位置参数应点名,实际 %v", err)
	}
	if _, _, _, _, err := fileArgs(config{}, []string{"a.bin", "-a", "ag"}, usage); err == nil || !strings.Contains(err.Error(), "需要 <local-path> <remote-path>") {
		t.Errorf("少一个位置参数应说明用法,实际 %v", err)
	}
}
