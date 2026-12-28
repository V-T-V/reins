package main

// tag add / remove 此前只是让 Agent 回显一句「标签已更新 / 已删除」——什么都没改,却显示成功。

import (
	"strings"
	"testing"
)

func TestTagAddRemoveDoNotPretend(t *testing.T) {
	fr, tasks := opsRelay(t, "windows/amd64", opsOK(""))
	for _, args := range [][]string{{"add", "-a", "a1", "env=prod"}, {"remove", "-a", "a1", "env"}} {
		var err error
		out := captureStdout(t, func() { err = cmdTag(fr.cfg(), args) })
		if err == nil {
			t.Errorf("%v: 应如实报「改不了」,实际输出: %s", args, out)
			continue
		}
		if !strings.Contains(err.Error(), "config.json") {
			t.Errorf("%v: 应说明怎么改标签: %v", args, err)
		}
		if strings.Contains(out, "标签已更新") || strings.Contains(out, "标签已删除") {
			t.Errorf("%v: 不该显示已更新 / 已删除: %s", args, out)
		}
	}
	if n := len(tasks()); n != 0 {
		t.Errorf("改不了就不该往 Agent 下发任务,实际下发了 %d 个", n)
	}

	// 参数校验还在:格式不对先报格式,不报「未实现」
	for _, c := range [][]string{{"add", "env=prod"}, {"add", "-a", "a1", "env"}, {"remove", "-a", "a1"}, {"remove", "-a", "a1", "a=b"}} {
		if err := cmdTag(fr.cfg(), c); err == nil || err == errTagNotImplemented {
			t.Errorf("%v: 应报参数错误,实际 %v", c, err)
		}
	}
}

func TestTagListIsSorted(t *testing.T) {
	fr := newFakeRelay(t) // a1 的标签:env=prod、role=web
	var err error
	out := captureStdout(t, func() { err = cmdTag(fr.cfg(), []string{"list"}) })
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if !strings.Contains(out, "a1") || !strings.Contains(out, "[env=prod,role=web]") && !strings.Contains(out, "env=prod,role=web") {
		t.Errorf("应按标签名排序列出 a1 的标签: %s", out)
	}
	out = captureStdout(t, func() { err = cmdTag(fr.cfg(), []string{"list", "--tag", "role=db"}) })
	if err != nil {
		t.Fatalf("不该报错: %v", err)
	}
	if strings.Contains(out, "a1") {
		t.Errorf("没有 Agent 带 role=db,不该列出 a1: %s", out)
	}
}
