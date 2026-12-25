package link

import (
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/id"
)

const (
	journalKeep = 500
	journalAge  = 7 * 24 * time.Hour
)

// journal 对应 commands.json，保证持久命令只执行一次：执行前先记录“已开始”，完成后记录结果。
type journal struct {
	mu      sync.Mutex
	path    string
	entries []*journalEntry // 按开始时间升序
}

type journalEntry struct {
	ID        string             `json:"id"`
	StartedAt time.Time          `json:"started_at"`
	Result    *protocol.Envelope `json:"result,omitempty"` // 为空表示正在执行
}

func openJournal(path string) (*journal, error) {
	j := &journal{path: path}
	if _, err := state.ReadJSON(path, &j.entries); err != nil {
		// 不因此停掉隧道：配置命令另有修订号防止重复应用。损坏的文件留作排查。
		if renameErr := os.Rename(path, path+".corrupt"); renameErr != nil {
			return nil, fmt.Errorf("%w；且无法移走: %w", err, renameErr)
		}
		j.entries = nil
		return j, err
	}
	interrupted := false
	for _, e := range j.entries {
		if e.Result == nil {
			r := newResult(e.ID, nil, &protocol.Error{Code: protocol.ErrInterrupted, Message: "agent 在执行过程中重启"})
			e.Result, interrupted = &r, true
		}
	}
	if interrupted {
		return j, j.save()
	}
	return j, nil
}

// result 返回已保存的结果；没有或仍在执行时返回 nil。
func (j *journal) result(cmdID string) *protocol.Envelope {
	j.mu.Lock()
	defer j.mu.Unlock()
	if e := j.find(cmdID); e != nil {
		return e.Result
	}
	return nil
}

func (j *journal) find(cmdID string) *journalEntry {
	for _, e := range slices.Backward(j.entries) {
		if e.ID == cmdID {
			return e
		}
	}
	return nil
}

func (j *journal) begin(cmdID string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	old := j.entries
	j.entries = append(slices.Clone(old), &journalEntry{ID: cmdID, StartedAt: time.Now().UTC()})
	j.prune()
	if err := j.save(); err != nil {
		j.entries = old
		return err
	}
	return nil
}

// finish 保存结果。写盘失败时内存中仍有结果，本次运行期间不会重复执行。
func (j *journal) finish(cmdID string, r protocol.Envelope) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if e := j.find(cmdID); e != nil {
		e.Result = &r
	}
	return j.save()
}

func (j *journal) prune() {
	cut := time.Now().Add(-journalAge)
	n := len(j.entries) - journalKeep
	j.entries = slices.DeleteFunc(j.entries, func(e *journalEntry) bool {
		n--
		return n >= 0 && e.Result != nil && e.StartedAt.Before(cut)
	})
}

func (j *journal) save() error { return state.WriteJSON(j.path, j.entries) }

// newResult 组装命令结果。出错时也可以附带 payload，例如 stale_revision 时的当前状态。
func newResult(cmdID string, payload any, e *protocol.Error) protocol.Envelope {
	env, err := protocol.NewEnvelope(id.New("res"), protocol.TypeResult, cmdID, payload)
	if err != nil {
		env, _ = protocol.NewEnvelope(id.New("res"), protocol.TypeResult, cmdID, nil)
		e = &protocol.Error{Code: protocol.ErrInternal, Message: "无法序列化结果"}
	}
	env.Error = e
	return env
}
