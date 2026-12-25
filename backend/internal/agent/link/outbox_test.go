package link

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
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

func TestOutboxStats(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	o := openTestOutbox(t, dir)
	put := func(instance, day, epoch string, in int64) {
		t.Helper()
		if err := o.putStats(protocol.StatsBatch{InstanceID: instance, ServerDay: day, Epoch: epoch, Proxies: []protocol.ProxySample{{TodayIn: in}}}); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	due := func(resend time.Duration) (got []string) {
		t.Helper()
		ids = nil
		for _, e := range o.due(resend) {
			v, err := protocol.Decode[protocol.StatsBatch](e)
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, e.ID)
			got = append(got, fmt.Sprintf("%s%d#%d", v.InstanceID, v.Proxies[0].TodayIn, v.Sequence))
		}
		return got
	}
	expect := func(why string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("%s: %v，期望 %v", why, got, want)
		}
	}
	put("a", "d1", "e1", 1)
	put("a", "d1", "e1", 2)
	put("b", "d1", "e1", 3)
	put("a", "d1", "e2", 4) // 重启前的最后一份保留
	put("a", "d2", "e2", 5) // 跨日前的最后一份保留
	put("a", "d2", "e2", 6)
	if err := os.WriteFile(filepath.Join(dir, "outbox", "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	stream := o.last["a"].ID
	o = openTestOutbox(t, dir) // 重启后仍在

	expect("每个实例只发最早一份", due(time.Minute), "a2#2", "b3#1")
	expect("确认前不发后一份", due(time.Minute))
	put("a", "d2", "e2", 7)
	expect("未确认的重发", due(0), "a2#2", "b3#1")
	for _, want := range []string{"a4#3", "a7#6"} {
		for _, msgID := range ids {
			o.ack(msgID)
		}
		expect("确认后发下一份", due(time.Minute), want)
	}
	put("a", "d2", "e2", 8) // 前一份已发出，不合并
	expect("等待确认", due(time.Minute))
	o.ack(ids0(o))
	expect("确认后", due(time.Minute), "a8#7")
	o.ack(ids[0])
	if files, _ := os.ReadDir(filepath.Join(dir, "outbox")); len(files) != 0 {
		t.Fatalf("确认后残留 %d 个文件", len(files))
	}

	o = openTestOutbox(t, dir)
	put("a", "d2", "e2", 9)
	expect("全部确认并重启后序号继续", due(time.Minute), "a9#8")
	if o.last["a"].ID != stream || stream == "" || stream == o.last["b"].ID {
		t.Fatal("stream_id 应按实例区分且重启不变")
	}
}

// 本地流记录丢失后换用新的流：旧流的样本丢弃，事件保留；新流的 ID 在 hello 中上报且之后不变。
func TestStreamReplaced(t *testing.T) {
	t.Parallel()
	d := newDevice(t, "", "", nil)
	l := newLink(t, d.dir, "http://127.0.0.1:1", "")
	reports := func(l *Link) (string, string) {
		t.Helper()
		l.Reports(func() []protocol.InstanceReport {
			return []protocol.InstanceReport{{InstanceID: "s", Kind: protocol.KindFRPS}, {InstanceID: "c", Kind: protocol.KindFRPC}}
		})
		r, err := l.instanceReports()
		if err != nil {
			t.Fatal(err)
		}
		return r[0].StreamID, r[1].StreamID
	}
	old, frpc := reports(l) // 还没有样本时也要上报
	if old == "" || frpc != "" {
		t.Fatalf("frps %q，frpc %q", old, frpc)
	}
	l.ReportStats(protocol.StatsBatch{InstanceID: "s"})
	l.Emit(protocol.Event{Type: "x"})
	first, err := protocol.Decode[protocol.StatsBatch](l.outbox.items[0].Envelope)
	if err != nil || first.StreamID != old || first.Sequence != 1 {
		t.Fatalf("%+v %v", first, err)
	}
	l = newLink(t, d.dir, "http://127.0.0.1:1", "")
	if again, _ := reports(l); again != old || len(l.outbox.items) != 2 {
		t.Fatal("重启后流不应变化，待发消息应保留")
	}
	if err := os.Remove(d.dir.Path("streams.json")); err != nil {
		t.Fatal(err)
	}
	l = newLink(t, d.dir, "http://127.0.0.1:1", "")
	if len(l.outbox.items) != 1 || l.outbox.items[0].Envelope.Type != protocol.TypeEvent {
		t.Fatalf("应只丢弃旧流的样本，剩余 %d 条", len(l.outbox.items))
	}
	if next, _ := reports(l); next == old || next == "" {
		t.Fatal("应换用新的流")
	}
}

func ids0(o *outbox) string { return o.items[0].Envelope.ID }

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
