package main

import (
	"testing"
	"time"
)

// formatCronRun 的单元面(第五轮第四十批;用到新标识符,只在修后编译——修前的红由 cron_enabled_test.go 里的用例给)。

func TestFormatCronRun(t *testing.T) {
	if formatCronRun(0) != cronTestNever || formatCronRun(-1) != cronTestNever {
		t.Errorf("0 / 负数应显示 %q,实际 %q / %q", cronTestNever, formatCronRun(0), formatCronRun(-1))
	}
	thisYear := time.Date(time.Now().Year(), 3, 5, 7, 8, 9, 0, time.Local)
	if got := formatCronRun(thisYear.UnixMilli()); got != thisYear.Format(cronTestRunLayout) {
		t.Errorf("今年的时刻应是 %q,实际 %q", thisYear.Format(cronTestRunLayout), got)
	}
	old := thisYear.AddDate(-1, 0, 0)
	if got := formatCronRun(old.UnixMilli()); got != old.Format("2006-01-02 15:04:05") {
		t.Errorf("不是今年的时刻应带年份,实际 %q", got)
	}
}
