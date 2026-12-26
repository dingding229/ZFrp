package node

import (
	"context"
	"time"
)

// FastTimers 缩短时间参数，须在建立连接前调用。
func (m *Module) FastTimers() {
	m.timing.hello = 500 * time.Millisecond
	m.timing.probe = 500 * time.Millisecond
	m.timing.closeGrace = 500 * time.Millisecond
	m.timing.retry = 50 * time.Millisecond
	m.timing.call = 500 * time.Millisecond
	m.timing.fence = 200 * time.Millisecond
}

func (m *Module) SetHeartbeat(d time.Duration) { m.timing.heartbeat = d }
func (m *Module) BeforeRegister(f func())      { m.beforeRegister = f }
func (m *Module) BeforeReplace(f func())       { m.beforeReplace = f }
func (m *Module) BeforeAccept(f func())        { m.beforeAccept = f }
func (m *Module) BeforeSend(f func())          { m.beforeSend = f }
func (m *Module) SetInboundBytes(n int64)      { m.inboundBytes = n }
func (m *Module) SetFence(d time.Duration)     { m.timing.fence = d }
func (m *Module) Sweep(ctx context.Context)    { m.sweep(ctx) }

var (
	FreeNameMax = maxNameLen
	Clip        = clip
)

func (m *Module) AfterFenceTimeout(f func())         { m.afterFenceTimeout = f }
func (m *Module) BeforeDisconnect(f func())          { m.beforeDisconnect = f }
func (m *Module) BeforeCallCheck(f func())           { m.beforeCallCheck = f }
func (m *Module) SetHandlerTimeout(d time.Duration)  { m.timing.handler = d }
func (m *Module) SetShutdownTimeout(d time.Duration) { m.timing.shutdown = d }
