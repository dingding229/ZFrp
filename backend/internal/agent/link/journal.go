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
	journalAge  = 37 * 24 * time.Hour // 命令有效期 30 天加余量，保证仍可能重发的命令都有记录
)

// journal 对应 commands.json，保存持久命令的最终结果，保证已完成的命令不会再次执行。
// 没有结果的命令不在其中：中断后由处理函数按命令 ID 识别上次的进度。
type journal struct {
	mu      sync.Mutex
	path    string
	entries []journalEntry // 按完成时间升序
}

type journalEntry struct {
	ID         string            `json:"id"`
	FinishedAt time.Time         `json:"finished_at"`
	Result     protocol.Envelope `json:"result"`
}

func openJournal(path string) (*journal, error) {
	j := &journal{path: path}
	if _, err := state.ReadJSON(path, &j.entries); err != nil {
		// 不因此停掉隧道：实例命令另有序号防止重复应用。损坏的文件留作排查。
		if renameErr := os.Rename(path, path+".corrupt"); renameErr != nil {
			return nil, fmt.Errorf("%w；且无法移走: %w", err, renameErr)
		}
		j.entries = nil
		return j, err
	}
	return j, nil
}

// result 返回已保存的结果，没有则为 nil。
func (j *journal) result(cmdID string) *protocol.Envelope {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, e := range slices.Backward(j.entries) {
		if e.ID == cmdID {
			return &e.Result
		}
	}
	return nil
}

// save 写入最终结果；失败时不保留，调用方应稍后重试。
func (j *journal) save(cmdID string, r protocol.Envelope) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now().UTC()
	surplus := len(j.entries) + 1 - journalKeep
	var next []journalEntry
	for i, e := range j.entries {
		if i < surplus && now.Sub(e.FinishedAt) > journalAge {
			continue
		}
		next = append(next, e)
	}
	next = append(next, journalEntry{ID: cmdID, FinishedAt: now, Result: r})
	if err := state.WriteJSON(j.path, next); err != nil {
		return err
	}
	j.entries = next
	return nil
}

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
