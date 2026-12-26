package link

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/node/nodetest"
)

func openTestOutbox(t *testing.T, dir string) *outbox {
	t.Helper()
	o, err := openOutbox(state.Dir(dir), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// 发送 hello 时向采集模块取得 frps 的流 ID；取不到只影响流量统计，不妨碍接入。
func TestHelloStreams(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var got []protocol.InstanceReport
	p := nodetest.New(t, func(m *node.Module) {
		m.OnConnect(func(_ context.Context, _ string, h protocol.Hello) error {
			mu.Lock()
			defer mu.Unlock()
			got = h.Instances
			return nil
		})
	})
	newDevice(t, p.URL, p.Code("a", ""), func(l *Link) {
		l.Reports(func() []protocol.InstanceReport {
			return []protocol.InstanceReport{{InstanceID: "s", Kind: protocol.KindFRPS}, {InstanceID: "bad", Kind: protocol.KindFRPS}, {InstanceID: "c", Kind: protocol.KindFRPC}}
		})
		l.Streams(func(instanceID string) (string, error) {
			if instanceID == "bad" {
				return "", errors.New("磁盘错误")
			}
			return "str_" + instanceID, nil
		})
	}).start().online(p)
	eventually(t, "收到 hello", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 3
	})
	if got[0].StreamID != "str_s" || got[1].StreamID != "" || got[2].StreamID != "" {
		t.Fatalf("%+v", got)
	}
}

func TestOutboxEventLimit(t *testing.T) {
	t.Parallel()
	o := openTestOutbox(t, t.TempDir())
	for i := range maxEvents + 5 {
		if err := o.putEvent(protocol.Event{Type: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	o.reconnected()
	first, _ := protocol.Decode[protocol.Event](o.items[0].Envelope)
	last, _ := protocol.Decode[protocol.Event](o.items[len(o.items)-1].Envelope)
	if len(o.items) != maxEvents || first.Type != "6" || last.Type != "agent.events_dropped" {
		t.Fatalf("%d 条，首条 %s，末条 %s", len(o.items), first.Type, last.Type)
	}
	o.reconnected()
	if n := len(o.items); n != maxEvents {
		t.Fatalf("说明被重复添加: %d", n)
	}
}

// 未确认的消息不超过窗口，确认后立即补上。
func TestOutboxWindow(t *testing.T) {
	t.Parallel()
	o := openTestOutbox(t, t.TempDir())
	put := func(n, size int) {
		t.Helper()
		for range n {
			if err := o.putEvent(protocol.Event{Type: "x", Message: strings.Repeat("x", size)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	put(windowCount+10, 1)
	sent := o.due(time.Minute)
	if len(sent) != windowCount || len(o.due(time.Minute)) != 0 {
		t.Fatalf("发送了 %d 条", len(sent))
	}
	<-o.wake
	o.ack(sent[0].ID)
	select {
	case <-o.wake:
	default:
		t.Fatal("确认后应唤醒发送")
	}
	if n := len(o.due(time.Minute)); n != 1 {
		t.Fatalf("补发 %d 条", n)
	}

	o = openTestOutbox(t, t.TempDir())
	put(6, windowBytes/4)
	if n := len(o.due(time.Minute)); n != 3 { // 加上外层字段，第四条会超出
		t.Fatalf("按字节应限制为 3 条，实际 %d", n)
	}
}

// 离线期间的事件在重连后补发，经过 agent 重启也不丢失、不重复。
func TestOfflineEventsDelivered(t *testing.T) {
	t.Parallel()
	p := nodetest.New(t, nil)
	d := newDevice(t, p.URL, p.Code("a", ""), nil).start().online(p)
	p.Stop()
	const n = 2*windowCount + 5 // 超过一个窗口，须靠确认推动后续发送
	for i := range n {
		d.link.Emit(protocol.Event{Level: protocol.LevelInfo, Type: "offline", Message: fmt.Sprint(i)})
	}
	d.stop()
	p.Start()
	d.start()
	eventually(t, "补发完成", func() bool {
		d.link.outbox.mu.Lock()
		defer d.link.outbox.mu.Unlock()
		return len(d.link.outbox.items) == 0
	})
	if got := countEvents(p, "offline"); got != n {
		t.Fatalf("事件数 %d", got)
	}
}

func TestJournal(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "commands.json")
	j, err := openJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	at := func(name string, age time.Duration) journalEntry {
		return journalEntry{ID: name, FinishedAt: time.Now().Add(-age), Result: newResult(name, nil, nil)}
	}
	const day = 24 * time.Hour
	j.entries = []journalEntry{at("ancient", 38*day), at("reachable", 36*day)}
	for i := range journalKeep {
		j.entries = append(j.entries, at(fmt.Sprint(i), 38*day))
	}
	if err := j.save("new", newResult("new", nil, nil)); err != nil {
		t.Fatal(err)
	}
	if j, err = openJournal(path); err != nil {
		t.Fatal(err)
	}
	// 多出 3 条：删除其中超过 37 天的，仍可能重发的保留。
	if j.result("ancient") != nil || j.result("reachable") == nil || j.result("0") != nil || j.result("1") == nil || j.result("new") == nil {
		t.Fatal("清理范围不符")
	}
	again, _ := openJournal(path)
	if again.result("new").ID != j.result("new").ID {
		t.Fatal("同一结果的消息 ID 应保持不变")
	}

	if err := os.WriteFile(path, []byte("["), 0o600); err != nil {
		t.Fatal(err)
	}
	if j, err := openJournal(path); j == nil || err == nil {
		t.Fatal("损坏时应报告错误但仍可继续")
	}
	if _, err := os.Stat(path + ".corrupt"); err != nil {
		t.Fatal("应保留损坏的文件")
	}
}

func TestBackoff(t *testing.T) {
	t.Parallel()
	var b backoff
	for _, base := range []time.Duration{1, 2, 4, 8, 16, 32, 60, 60} {
		base *= time.Second
		if d := b.next(defaultTiming); d < base/2 || d > base*3/2 {
			t.Fatalf("基准 %v，得到 %v", base, d)
		}
	}
}
