package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	p "github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	ver "github.com/dingding229/ZFrp/backend/internal/version"
)

type simulator struct {
	index            int
	id, name, secret string
	instances        map[string]p.InstanceReport
	results          map[string]p.Envelope
	order            []string
	traffic          atomic.Pointer[[]string]
	seq              int64
	connected        atomic.Bool
	applies          atomic.Uint64
	sessions         atomic.Uint64
	disconnect       atomic.Int64
}

func enroll(ctx context.Context, api *client, index int, name, code string) (*simulator, error) {
	secret := p.NewSecret()
	hash, err := p.HashSecret(secret)
	if err != nil {
		return nil, err
	}
	var enrolled p.EnrollResponse
	err = api.do(ctx, "POST", "/agent/enroll", 200, p.EnrollRequest{Code: code, SecretSHA256: hex.EncodeToString(hash), Hostname: name, OS: "linux", Arch: "amd64", AgentVersion: "load"}, &enrolled)
	if err != nil {
		return nil, err
	}
	return &simulator{index: index, id: enrolled.NodeID, name: name, secret: secret, instances: make(map[string]p.InstanceReport), results: make(map[string]p.Envelope)}, nil
}

var messageSeq atomic.Uint64

func messageID() string { return fmt.Sprintf("load-%d", messageSeq.Add(1)) }

func wsWrite(ctx context.Context, c *websocket.Conn, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return wsjson.Write(ctx, c, v)
}
func wsRead(ctx context.Context, c *websocket.Conn, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return wsjson.Read(ctx, c, v)
}
func (s *simulator) reports() []p.InstanceReport {
	out := make([]p.InstanceReport, 0, len(s.instances))
	for _, v := range s.instances {
		out = append(out, v)
	}
	return out
}
func (s *simulator) run(ctx context.Context) {
	for ctx.Err() == nil {
		if t := time.Unix(0, s.disconnect.Load()); t.After(time.Now()) {
			pause(ctx, time.Until(t))
			continue
		}
		_ = s.session(ctx)
		pause(ctx, time.Duration(150+s.index%25*19)*time.Millisecond)
	}
}
func pause(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}
func (s *simulator) session(ctx context.Context) error {
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	c, _, err := websocket.Dial(dial, base+p.ConnectPath, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + s.id + "." + s.secret}}})
	cancel()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer func() { s.connected.Store(false); stop(); c.CloseNow() }()
	c.SetReadLimit(4 << 20)
	send := func(t p.Type, data any) error {
		e, err := p.NewEnvelope(messageID(), t, "", data)
		if err != nil {
			return err
		}
		return wsWrite(ctx, c, e)
	}
	err = send(p.TypeHello, p.Hello{ProtocolMin: p.MinVersion, ProtocolMax: p.MaxVersion, AgentVersion: "load", Hostname: s.name, OS: "linux", Arch: "amd64", BootID: s.name, Capabilities: []string{p.CapFRPS, p.CapFRPC, p.CapLogs, p.CapStats, p.CapUpgrade}, Instances: s.reports()})
	if err != nil {
		return err
	}
	var e p.Envelope
	if err = wsRead(ctx, c, &e); err != nil {
		return err
	}
	if e.Type != p.TypeWelcome {
		return fmt.Errorf("expected welcome, got %s", e.Type)
	}
	w, err := p.Decode[p.Welcome](e)
	if err != nil {
		return err
	}
	s.connected.Store(true)
	s.sessions.Add(1)
	inbox := make(chan p.Envelope)
	go func() {
		defer close(inbox)
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				return
			}
			v, err := p.ParseEnvelope(b)
			if err != nil {
				return
			}
			select {
			case inbox <- v:
			case <-ctx.Done():
				return
			}
		}
	}()
	hb := time.NewTicker(time.Duration(max(1, w.HeartbeatSeconds)) * time.Second)
	defer hb.Stop()
	status := time.NewTicker(time.Duration(29+s.index%7) * time.Second)
	defer status.Stop()
	pulse := time.NewTicker(time.Second)
	defer pulse.Stop()
	start := time.Now()
	nextStats := start.Add(time.Duration(s.index%17) * time.Second)
	subs := map[string]string{}
	var lastSent int64
	pending := map[string]p.Envelope{}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e, ok := <-inbox:
			if !ok {
				return fmt.Errorf("agent connection closed")
			}
			if e.Type == p.TypeAck {
				delete(pending, e.ReplyTo)
				continue
			}
			result, err := s.command(e, subs)
			if err != nil {
				return err
			}
			if err = wsWrite(ctx, c, result); err != nil {
				return err
			}
		case <-hb.C:
			if err := send(p.TypeHeartbeat, p.Heartbeat{UptimeSeconds: int64(time.Since(start).Seconds())}); err != nil {
				return err
			}
		case <-status.C:
			if err := send(p.TypeInstanceStatus, p.InstanceStatus{Instances: s.reports(), Full: true}); err != nil {
				return err
			}
		case now := <-pulse.C:
			if now.UnixNano() < s.disconnect.Load() {
				return nil
			}
			if !now.Before(nextStats) {
				nextStats = now.Add(time.Duration(max(1, w.StatsIntervalSeconds)) * time.Second)
				if len(pending) == 0 {
					if batch := s.stats(now.UTC()); batch != nil {
						v, err := p.NewEnvelope(messageID(), p.TypeStatsBatch, "", batch)
						if err != nil {
							return err
						}
						pending[v.ID] = v
					}
				}
				for _, v := range pending {
					if err := wsWrite(ctx, c, v); err != nil {
						return err
					}
				}
			}
			tick := now.Unix()
			if tick > lastSent {
				for sub, id := range subs {
					from := max(lastSent, tick-1)
					line := sampleLine(id, tick)
					chunk := p.LogChunk{PosEpoch: s.name, SubscriptionID: sub, Lines: []p.LogLine{line}}
					if from == tick-1 {
						chunk.Covered = &p.LogCoverage{Start: position(tick), End: position(tick + 1)}
					}
					if err := send(p.TypeLogChunk, chunk); err != nil {
						return err
					}
				}
				lastSent = tick
			}
		}
	}
}

func position(t int64) string { return fmt.Sprintf("%032x", t) }
func sampleLine(id string, t int64) p.LogLine {
	stamp := time.Unix(t, 0).UTC()
	level := "info"
	if t%17 == 0 {
		level = "warn"
	}
	return p.LogLine{ID: fmt.Sprintf("%s-%d", id, t), Pos: position(t), Time: &stamp, Level: level, Text: fmt.Sprintf("simulated proxy status poll %d", t)}
}

func (s *simulator) stats(now time.Time) *p.StatsBatch {
	ids := s.traffic.Load()
	if ids == nil {
		return nil
	}
	for _, r := range s.instances {
		if r.Kind != p.KindFRPS || r.State != p.StateRunning {
			continue
		}
		s.seq++
		seconds := int64(now.Hour()*3600 + now.Minute()*60 + now.Second())
		samples := make([]p.ProxySample, 0, len(*ids))
		for i, id := range *ids {
			samples = append(samples, p.ProxySample{Name: id, TodayIn: seconds * int64(60+i%277), TodayOut: seconds * int64(80+i%113), CurrentConns: int64((i + int(now.Unix()/30)) % 7)})
		}
		return &p.StatsBatch{InstanceID: r.InstanceID, StreamID: r.StreamID, Sequence: s.seq, Epoch: r.Epoch, ServerDay: now.Format(time.DateOnly), SampledAt: now, Proxies: samples}
	}
	return nil
}

func (s *simulator) command(e p.Envelope, subs map[string]string) (p.Envelope, error) {
	if v, ok := s.results[e.ID]; ok {
		return v, nil
	}
	var payload any
	var fault *p.Error
	invalid := func(code p.ErrorCode) { fault = &p.Error{Code: code, Message: "simulator rejected command"} }
	switch e.Type {
	case p.TypeInstanceApply, p.TypeInstanceUpgrade:
		cfg, err := p.Decode[p.InstanceApply](e)
		if e.Type == p.TypeInstanceUpgrade {
			upgrade, decodeErr := p.Decode[p.InstanceUpgrade](e)
			cfg, err = upgrade.Apply, decodeErr
		}
		if err != nil {
			return p.Envelope{}, err
		}
		prev := s.instances[cfg.InstanceID]
		version := strings.TrimPrefix(cfg.Asset.Version, "v")
		if version == "" {
			version = ver.BaselineFRP
		}
		if cfg.Seq <= prev.HighestSeq || cfg.Revision < prev.HighestRevision {
			invalid(p.ErrStaleRevision)
			payload = p.ApplyResult{Report: prev}
			break
		}
		if p.ConfigDigest(cfg.Kind, version, cfg.Config, cfg.AuthToken) != cfg.Digest {
			invalid(p.ErrDigestMismatch)
			break
		}
		var rendered struct {
			Proxies []struct {
				Name, Type string
				RemotePort int
			}
		}
		if err = json.Unmarshal([]byte(cfg.Config), &rendered); err != nil {
			return p.Envelope{}, err
		}
		r := p.InstanceReport{InstanceID: cfg.InstanceID, Kind: cfg.Kind, FRPVersion: version, State: p.StateRunning, DesiredState: cfg.DesiredState, AppliedRevision: cfg.Revision, AppliedDigest: cfg.Digest, HighestRevision: cfg.Revision, HighestSeq: cfg.Seq, Epoch: prev.Epoch, StartedAt: prev.StartedAt, StreamID: prev.StreamID}
		method := "reload"
		if r.Epoch == "" {
			now := time.Now().UTC()
			r.StartedAt = &now
			r.Epoch = messageID()
			method = "install"
		}
		if cfg.Kind == p.KindFRPS && r.StreamID == "" {
			r.StreamID = messageID()
		}
		if r.DesiredState == p.DesiredStopped {
			r.State = p.StateStopped
		} else {
			for _, proxy := range rendered.Proxies {
				r.Proxies = append(r.Proxies, p.ProxyStatus{Name: proxy.Name, Type: proxy.Type, Status: "running", RemoteAddr: fmt.Sprintf("127.0.0.1:%d", proxy.RemotePort)})
			}
		}
		s.instances[cfg.InstanceID] = r
		payload = p.ApplyResult{Report: r, Method: method}
		s.applies.Add(1)
	case p.TypeInstanceControl:
		cmd, err := p.Decode[p.InstanceControl](e)
		if err != nil {
			return p.Envelope{}, err
		}
		r, ok := s.instances[cmd.InstanceID]
		if !ok {
			invalid(p.ErrInstanceNotFound)
			break
		}
		if cmd.Seq <= r.HighestSeq {
			invalid(p.ErrStaleRevision)
			payload = r
			break
		}
		r.HighestSeq = cmd.Seq
		if cmd.Action == p.ActionStop {
			r.State = p.StateStopped
			r.DesiredState = p.DesiredStopped
		} else {
			r.State = p.StateRunning
			r.DesiredState = p.DesiredRunning
			if cmd.Action == p.ActionRestart {
				r.Epoch = messageID()
			}
		}
		s.instances[r.InstanceID] = r
		payload = r
	case p.TypeInstanceRemove:
		cmd, err := p.Decode[p.InstanceRemove](e)
		if err != nil {
			return p.Envelope{}, err
		}
		r := s.instances[cmd.InstanceID]
		if cmd.Seq <= r.HighestSeq {
			invalid(p.ErrStaleRevision)
			payload = r
			break
		}
		delete(s.instances, cmd.InstanceID)
		r.InstanceID = cmd.InstanceID
		r.State = p.StateStopped
		r.HighestSeq = cmd.Seq
		payload = r
	case p.TypeLogsQuery:
		cmd, err := p.Decode[p.LogsQuery](e)
		if err != nil {
			return p.Envelope{}, err
		}
		if _, ok := s.instances[cmd.InstanceID]; !ok {
			invalid(p.ErrInstanceNotFound)
			break
		}
		end := time.Now().Unix() + 1
		start := end - int64(min(cmd.Limit, 100))
		v := p.LogsResult{PosEpoch: s.name, Covered: &p.LogCoverage{Start: position(start), End: position(end)}, Lines: []p.LogLine{}}
		for t := start; t < end; t++ {
			l := sampleLine(cmd.InstanceID, t)
			if strings.Contains(strings.ToLower(l.Text), strings.ToLower(cmd.Contains)) && (cmd.Level == "" || cmd.Level == "info" || cmd.Level == l.Level) {
				v.Lines = append(v.Lines, l)
			}
		}
		payload = v
	case p.TypeLogsSubscribe:
		cmd, err := p.Decode[p.LogsSubscribe](e)
		if err != nil {
			return p.Envelope{}, err
		}
		if _, ok := s.instances[cmd.InstanceID]; !ok {
			invalid(p.ErrInstanceNotFound)
			break
		}
		subs[cmd.SubscriptionID] = cmd.InstanceID
	case p.TypeLogsUnsubscribe:
		cmd, err := p.Decode[p.LogsUnsubscribe](e)
		if err != nil {
			return p.Envelope{}, err
		}
		delete(subs, cmd.SubscriptionID)
	default:
		invalid(p.ErrUnsupported)
	}
	v, err := p.NewEnvelope(messageID(), p.TypeResult, e.ID, payload)
	v.Error = fault
	if err == nil && e.Type.Durable() {
		s.results[e.ID] = v
		s.order = append(s.order, e.ID)
		if len(s.order) > 512 {
			delete(s.results, s.order[0])
			s.order = s.order[1:]
		}
	}
	return v, err
}
