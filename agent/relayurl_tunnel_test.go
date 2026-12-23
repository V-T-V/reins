package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/V-T-V/reins/executors"
	"github.com/V-T-V/reins/proto"
)

// 第五轮第八批后半:故障切换时被改写的配置、重连时被换掉的回调。

// TestAgentKeepsItsConfiguredRelayURL 故障切换到备用 Relay 之后:「当前连的是哪个」要是备用,
// 而配置里的 relay_url 还是主地址——Run 此前直接改写 a.cfg.RelayURL,同一时刻数据面连接和自动更新
// 轮询还在读它(数据竞态),配置也被改成了一次故障切换的结果。
func TestAgentKeepsItsConfiguredRelayURL(t *testing.T) {
	r1, r2 := newFakeRelay(t), newFakeRelay(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg := Config{AgentID: "failover-cfg-agent", RelayURL: r1.wsURL, RelayURLs: []string{r2.wsURL}, Heartbeat: 15 * time.Second}
	a := NewAgent(cfg, executors.New())
	go func() { _ = a.Run(ctx) }()
	if id := r1.waitRegister(t, 5*time.Second); id != cfg.AgentID {
		t.Fatalf("relay1 收到的 agentID 不符: %s", id)
	}

	// 另一个协程一直在问「当前连的是哪个 Relay」(数据面连接拨号、自动更新轮询都是这么问的)
	stop := make(chan struct{})
	var reader sync.WaitGroup
	reader.Add(1)
	go func() {
		defer reader.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = a.relayURL()
			}
		}
	}()

	r1.killConns()
	if id := r2.waitRegister(t, 12*time.Second); id != cfg.AgentID {
		t.Fatalf("没切到备用 Relay(收到 %q)", id)
	}
	close(stop)
	reader.Wait()

	if got := a.relayURL(); got != r2.wsURL {
		t.Errorf("现在连的是备用 Relay,「当前 Relay」却是 %s", got)
	}
	if a.cfg.RelayURL != r1.wsURL {
		t.Errorf("配置里的 relay_url 被改成了 %s(主地址是 %s)——配置是只读的,备用切回主时就没了主地址", a.cfg.RelayURL, r1.wsURL)
	}
}

// TestTunnelReadyCallbackSurvivesReconnects TunnelReady 的回调在每次(重)连接时被换掉,而任务协程可能正在发
// TunnelReady:一写一读必须同步。单机没有竞态检测器,这条由 CI 的 -race 守着。
func TestTunnelReadyCallbackSurvivesReconnects(t *testing.T) {
	var calls sync.Map
	stop := make(chan struct{})
	var sender sync.WaitGroup
	sender.Add(1)
	go func() {
		defer sender.Done()
		for {
			select {
			case <-stop:
				return
			default:
				tunnelMgr.sendReady(proto.TunnelReady{TunnelID: "t1"}, true)
			}
		}
	}()
	for i := 0; i < 2000; i++ {
		tunnelReadyCb = func(ready proto.TunnelReady) { calls.Store(ready.TunnelID, true) }
	}
	close(stop)
	sender.Wait()
	tunnelReadyCb = nil
}
