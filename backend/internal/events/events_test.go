package events

import "testing"

func TestPublishNeverBlocks(t *testing.T) {
	b := NewBus()
	s := b.Subscribe(1)
	b.Publish(NodeChanged, "nod_1", nil)
	b.Publish(NodeChanged, "nod_2", nil)
	if e := <-s.C; e.EntityID != "nod_1" || s.Dropped() != 1 {
		t.Fatalf("%+v dropped=%d", e, s.Dropped())
	}
	s.Close()
	b.Publish(NodeChanged, "nod_3", nil)
	if len(s.C) != 0 {
		t.Fatal("取消订阅后仍收到事件")
	}
}
