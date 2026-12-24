package main

// Agent 上报的能力列表与 Relay 的能力白名单必须对得上。

import (
	"slices"
	"testing"

	"github.com/V-T-V/reins/proto"
)

// TestAdvertisedCapabilitiesAreKnown 守住一条来回:Relay 注册时只认 proto.IsKnownCapability
// 里的能力名(其余丢掉),所以 Agent 实际装配出来的每一项能力都必须在里面。首版白名单只认
// 任务类型,update_dl 被丢掉 → Relay 判定 Agent 不支持下载式更新、全部降级内联二进制。
func TestAdvertisedCapabilitiesAreKnown(t *testing.T) {
	for _, role := range []string{"", "slave", "master"} {
		caps := advertisedCaps(registerExecutors(Config{Role: role}).Types(), true)
		if len(caps) == 0 {
			t.Fatalf("role=%q 能力列表为空", role)
		}
		for _, c := range caps {
			if !proto.IsKnownCapability(c) {
				t.Errorf("role=%q 上报的能力 %q 不在 proto 的已知能力里,会被 Relay 丢掉——请登记为 proto.Cap* 常量", role, c)
			}
		}
		if role != "master" && !slices.Contains(caps, proto.TaskUpdate) {
			t.Errorf("role=%q 应上报 update 能力(2026-08-18 生产实证过缺失的后果): %q", role, caps)
		}
	}

	// 终端能力按运行环境声明;两个传输 / 更新标记无条件上报
	plain := advertisedCaps([]string{proto.TaskFile}, false)
	if slices.Contains(plain, proto.CapShell) {
		t.Errorf("没有交互式终端时不应声明 shell: %q", plain)
	}
	if !slices.Contains(plain, proto.CapXferOffset) || !slices.Contains(plain, proto.CapUpdateDL) {
		t.Errorf("能力标记缺失: %q", plain)
	}

	// 不改动调用方传入的切片(以前直接往 disp.Types() 的返回值上 append)
	types := []string{proto.TaskPowerShell}
	_ = advertisedCaps(types, true)
	if len(types) != 1 {
		t.Errorf("executor 类型列表被改动了: %q", types)
	}
}
