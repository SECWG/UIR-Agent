package execution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"time"

	"github.com/SECWG/UIR-Agent/internal/protocol"
	"github.com/SECWG/UIR-Agent/internal/state"
)

// Engine 跨控制连接管理任务执行和持久化结果。
// mu 保护任务状态和调度表，flushMu 协调回传调度与关闭。两者同时使用时先获取 flushMu。
// sendMu 保护发送端的替换，网络写入期间不持有该锁。
type Engine struct {
	flushMu         sync.Mutex
	flushWake       chan struct{}
	resultRetry     map[string]time.Time
	cleanupRetry    map[string]time.Time
	transferring    map[string]bool
	transferWG      sync.WaitGroup
	downloadTool    func(context.Context, string) (io.ReadCloser, error)
	managementSlots chan struct{}
	ctx             context.Context
	stop            context.CancelFunc
	store           *state.Store
	mu              sync.Mutex
	cacheMu         sync.RWMutex // 扫描缓存时不能同时删除已确认任务的目录。
	records         map[string]*state.Record
	active          map[string]context.CancelFunc
	stopChecks      map[string]*stopCheck // 只跟踪当前引擎启动的进程。
	uninstalling    bool
	wg              sync.WaitGroup
	sendMu          sync.RWMutex
	send            func(any) error
}

const maxOutput = 64 << 20

const maxFile = 128 << 20

// maxCache 限制任务缓存总量，包含并发任务的预留输出和断线期间积压的待传文件。
const maxCache int64 = 2 << 30

const maxConcurrentTasks = 8

const maxPendingTasks = 10000

// NewEngine 加载待处理的记录，不重跑中断的命令。调用方须先关闭引擎，再关闭任务库。
func NewEngine(ctx context.Context, s *state.Store) (*Engine, error) {
	ctx, stop := context.WithCancel(ctx)
	e := &Engine{
		ctx:          ctx,
		stop:         stop,
		store:        s,
		records:      map[string]*state.Record{},
		active:       map[string]context.CancelFunc{},
		stopChecks:   map[string]*stopCheck{},
		flushWake:    make(chan struct{}, 1),
		resultRetry:  map[string]time.Time{},
		cleanupRetry: map[string]time.Time{},
		transferring: map[string]bool{},
	}
	e.managementSlots = make(chan struct{}, 2)
	records, err := s.PendingRecords()
	if err != nil {
		stop()
		return nil, err
	}
	for _, r := range records {
		if r.Result == nil {
			r.Result = protocol.EmptyResult(r.Run.ID, "unknown", "AGENT_RESTART", "Agent restarted before a durable final result; do not automatically repeat this command.")
			r.Result.Output.Stdout.Complete = false
			r.Result.Output.Stderr.Complete = false
			if err = s.Save(r); err != nil {
				stop()
				return nil, err
			}
		}
		e.records[r.Run.ID] = r
	}
	return e, nil
}

// Close 取消任务，等待执行和传输协程退出。
func (e *Engine) Close() {
	e.mu.Lock()
	e.stop()
	e.mu.Unlock() // 此后不再接收新任务。
	// 等待本轮调度结束，确保后续不会再启动传输协程。
	e.flushMu.Lock()
	e.flushMu.Unlock()
	e.wg.Wait()
	e.transferWG.Wait()
}

func (e *Engine) SetSender(f func(any) error) {
	e.sendMu.Lock()
	e.send = f
	e.sendMu.Unlock()
	e.mu.Lock()
	clear(e.resultRetry)
	e.mu.Unlock()
	e.wakeFlush()
}

func (e *Engine) wakeFlush() {
	select {
	case e.flushWake <- struct{}{}:
	default:
	}
}

// emitResult 要求调用方持有 mu。主动查询返回的结果也占用未确认窗口。
func (e *Engine) emitResult(r *state.Record) {
	if !r.Ack && !r.Cleaned {
		e.resultRetry[r.Run.ID] = time.Now().Add(resultRetryDelay)
	}
	e.emit(r.Result)
}

func (e *Engine) emit(v any) {
	e.sendMu.RLock()
	f := e.send
	e.sendMu.RUnlock()
	if f != nil {
		_ = f(v)
	}
}

func (e *Engine) save(r *state.Record) error {
	if err := e.store.Save(r); err != nil {
		e.stop()
		return fmt.Errorf("persist task: %w", err)
	}
	return nil
}

// occupiedSlots 在持有 mu 时统计执行名额。Unix 上未确认停止的进程仍占用一个名额。
// 其他结果不明的任务无法确定占用量，暂停接收新任务。
func (e *Engine) occupiedSlots(goos string) (int, bool) {
	occupied := len(e.active)
	for _, pending := range e.records {
		if !pending.Unresolved() {
			continue
		}
		kind := pending.Run.Command.Kind
		if (goos != "linux" && goos != "darwin") ||
			(kind != "script" && kind != "exec") ||
			pending.Result.Error == nil || pending.Result.Error.Code != "STOP_UNCONFIRMED" {
			return 0, false
		}
		occupied++
	}
	return occupied, true
}

func (e *Engine) Receive(raw []byte, clockOffset time.Duration) error {
	var envelope struct {
		Type         string `json:"type"`
		ID           string `json:"task_id"`
		RetryFiles   bool   `json:"retry_files"`
		AbandonFiles bool   `json:"abandon_files"`
		Reconciled   bool   `json:"reconciled"`
		CheckStop    bool   `json:"check_stop"`
	}
	if json.Unmarshal(raw, &envelope) != nil || !protocol.ValidID(envelope.ID) {
		return errors.New("invalid task envelope")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	r := e.records[envelope.ID]
	if r == nil {
		var err error
		r, err = e.store.Record(envelope.ID)
		if err != nil {
			e.stop()
			return fmt.Errorf("read task history: %w", err)
		}
	}
	switch envelope.Type {
	case "run":
		if e.ctx.Err() != nil {
			return e.ctx.Err()
		}
		if e.uninstalling {
			return errors.New("AGENT_UNINSTALLING")
		}
		run, err := protocol.DecodeRunMessage(raw)
		if err != nil {
			return err
		}
		normalized, _ := json.Marshal(run)
		sum := sha256.Sum256(normalized)
		hash := hex.EncodeToString(sum[:])
		if r != nil {
			if r.Hash != "" && r.Hash != hash {
				e.emit(protocol.Status(run.ID, "", "TASK_CONFLICT"))
			} else if r.Result != nil {
				e.emitResult(r)
			} else {
				e.emit(protocol.Status(run.ID, r.Phase, ""))
			}
			return nil
		}
		r = &state.Record{Run: run, Hash: hash, Phase: "accepted", Files: map[string]string{}, Uploaded: map[string]bool{}}
		fail := func(code, message string) error {
			r.Result = protocol.EmptyResult(run.ID, "failed", code, message)
			e.records[run.ID] = r
			if err := e.save(r); err != nil {
				return err
			}
			e.emitResult(r)
			e.wakeFlush()
			return nil
		}
		if err := validRun(run); err != nil {
			return fail("INVALID_TASK", err.Error())
		}
		expires, err := time.Parse(time.RFC3339Nano, run.Expires)
		if err != nil || !time.Now().Add(clockOffset).Before(expires) {
			return fail("EXPIRED", "Command expired before execution")
		}
		if len(e.records) >= maxPendingTasks {
			return fail("CACHE_FULL", "Local result cache is full; recover outstanding results before more execution")
		}
		occupied, known := e.occupiedSlots(runtime.GOOS)
		if !known {
			return fail("TASK_STATE_UNKNOWN", "An earlier task has an unknown execution state; verify it in the platform before starting another task")
		}
		if occupied >= maxConcurrentTasks {
			return fail("BUSY", "All execution slots are occupied; no command was started")
		}
		size, err := e.cacheBytes()
		if err != nil {
			return fail("CACHE_UNAVAILABLE", "Unable to inspect local task storage")
		}
		// size 已包含落盘数据，只为运行中的任务和新任务预留后续输出空间。
		reserved := int64(len(e.active)+1) * maxOutput * 2
		if size > maxCache-reserved {
			return fail("CACHE_FULL", "Local result cache is full; recover outstanding results before more execution")
		}
		e.records[run.ID] = r
		if err = e.save(r); err != nil {
			return err
		}
		taskCtx, cancel := context.WithTimeout(e.ctx, time.Duration(run.Timeout)*time.Millisecond)
		e.active[run.ID] = cancel
		e.emit(protocol.Status(run.ID, "accepted", ""))
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			defer cancel()
			e.execute(taskCtx, r)
		}()
	case "query":
		if r == nil {
			e.emit(protocol.Status(envelope.ID, "not_found", ""))
		} else if r.Result != nil {
			e.emitResult(r)
			if envelope.RetryFiles && !e.uninstalling && !r.Cleaned && !r.Abandoned {
				for fileID, saved := range r.Transfers {
					if !r.Uploaded[fileID] && !e.transferring[r.Run.ID+"/"+fileID] && (saved.State == "failed" || saved.State == "retrying") {
						r.Transfers[fileID] = state.TransferCheckpoint{Transfer: protocol.Transfer{FileID: fileID, State: "uploading"}}
					}
				}
				if err := e.save(r); err != nil {
					return err
				}
				e.wakeFlush()
			}
			for fileID, saved := range r.Transfers {
				if !r.Uploaded[fileID] {
					e.emitTransfer(r.Run.ID, saved.Transfer)
				}
			}
		} else {
			e.emit(protocol.Status(envelope.ID, r.Phase, ""))
		}
	case "cancel":
		if r == nil {
			r = &state.Record{
				Run:      protocol.Run{ID: envelope.ID},
				Result:   protocol.EmptyResult(envelope.ID, "canceled", "", ""),
				Files:    map[string]string{},
				Uploaded: map[string]bool{},
			}
			e.records[envelope.ID] = r
			if err := e.save(r); err != nil {
				return err
			}
		}
		if r.Result != nil {
			e.emitResult(r)
			e.wakeFlush()
		} else if cancel := e.active[envelope.ID]; cancel != nil {
			r.Phase = "stopping"
			if err := e.save(r); err != nil {
				return err
			}
			cancel()
			e.emit(protocol.Status(envelope.ID, "stopping", ""))
		}
	case "ack":
		if r != nil &&
			r.Result != nil &&
			(!r.Ack ||
				(envelope.AbandonFiles &&
					!r.Abandoned) ||
				(envelope.Reconciled &&
					!r.Reconciled &&
					r.Result.State == "unknown")) {
			r.Ack = true
			if envelope.AbandonFiles && r.Result.State != "unknown" {
				r.Abandoned = true
			}
			if envelope.Reconciled && r.Result.State == "unknown" {
				r.Reconciled = true
				delete(e.stopChecks, envelope.ID)
			}
			if err := e.save(r); err != nil {
				return err
			}
			delete(e.resultRetry, r.Run.ID)
			e.wakeFlush()
		}
		// 普通结果回执不能解除未知状态，只有平台明确要求时才再次检查进程是否停止。
		if envelope.CheckStop && r != nil && r.Unresolved() {
			e.checkStop(envelope.ID)
		}
	default:
		return errors.New("unsupported server message")
	}
	return nil
}
