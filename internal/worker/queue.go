package worker

import (
	"context"
	"errors"
	"sync"

	"yoyaku/internal/interpreter"
)

// ErrQueueFull은 로컬 추론 대기열이 상한에 도달하고 밀어낼 더 낮은 우선순위 작업도 없을 때 반환한다.
var ErrQueueFull = errors.New("Local inference queue is full")

const (
	prioritySummary      = 1 // 비동기 예약 정보 요약 (유휴 시점 전용)
	priorityProvisional  = 2 // 점원 잠정 자막
	priorityMockShop     = 3 // 모의 매장 점원 응답
	priorityFinalCaption = 4 // 점원 확정 자막
	priorityJudge        = 5 // R/W 의미 완결 판단
	priorityUserCommit   = 6 // 사용자 확정 발화 번역 (최우선)
)

type enqueueOptions struct {
	priority           int
	skipIfHigherQueued bool
	onlyWhenIdle       bool
}

type task struct {
	ctx      context.Context
	priority int
	seq      uint64
	run      func(context.Context) (any, error)
	result   chan outcome
}

type outcome struct {
	value any
	err   error
}

// queue는 단일 슬롯 로컬 모델 서버로 요청을 직렬화하면서 우선순위 순으로 꺼내 실행하는 유한 대기열이다.
// 같은 우선순위에서는 먼저 들어온 요청을 먼저 처리하고, 이미 취소된 대기 요청은 모델에 보내지 않고 건너뛴다.
type queue struct {
	ctx   context.Context
	limit int
	wake  chan struct{}

	mu      sync.Mutex
	pending []*task
	running bool
	closed  bool
	nextSeq uint64
}

func newQueue(ctx context.Context, limit int) *queue {
	if limit < 1 {
		limit = 1
	}
	q := &queue{
		ctx:   ctx,
		limit: limit,
		wake:  make(chan struct{}, 1),
	}
	go q.loop()
	return q
}

func (q *queue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *queue) pruneLocked() {
	kept := q.pending[:0]
	for _, job := range q.pending {
		if err := job.ctx.Err(); err != nil {
			job.result <- outcome{err: err}
			continue
		}
		kept = append(kept, job)
	}
	for i := len(kept); i < len(q.pending); i++ {
		q.pending[i] = nil
	}
	q.pending = kept
}

func (q *queue) popLocked() *task {
	q.pruneLocked()
	if len(q.pending) == 0 {
		return nil
	}
	best := 0
	for i := 1; i < len(q.pending); i++ {
		a, b := q.pending[i], q.pending[best]
		if a.priority > b.priority || (a.priority == b.priority && a.seq < b.seq) {
			best = i
		}
	}
	job := q.pending[best]
	copy(q.pending[best:], q.pending[best+1:])
	q.pending[len(q.pending)-1] = nil
	q.pending = q.pending[:len(q.pending)-1]
	return job
}

func (q *queue) loop() {
	for {
		q.mu.Lock()
		for {
			if q.ctx.Err() != nil {
				q.closed = true
				for _, job := range q.pending {
					job.result <- outcome{err: q.ctx.Err()}
				}
				q.pending = nil
				q.mu.Unlock()
				return
			}
			job := q.popLocked()
			if job == nil {
				break
			}
			q.running = true
			q.mu.Unlock()

			var value any
			var err error
			if job.ctx.Err() != nil {
				err = job.ctx.Err()
			} else {
				value, err = job.run(job.ctx)
			}
			job.result <- outcome{value: value, err: err}

			q.mu.Lock()
			q.running = false
		}
		q.mu.Unlock()

		select {
		case <-q.ctx.Done():
		case <-q.wake:
		}
	}
}

func (q *queue) pendingLen() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.pending)
}

func (q *queue) do(ctx context.Context, fn func(context.Context) (any, error)) (any, error) {
	return q.doWith(ctx, enqueueOptions{priority: priorityFinalCaption}, fn)
}

func (q *queue) doWith(ctx context.Context, opts enqueueOptions, fn func(context.Context) (any, error)) (any, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(q.ctx, cancel)
	defer stop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	job := &task{
		ctx:      ctx,
		priority: opts.priority,
		run:      fn,
		result:   make(chan outcome, 1),
	}

	q.mu.Lock()
	if q.closed || q.ctx.Err() != nil {
		q.mu.Unlock()
		return nil, q.ctx.Err()
	}
	q.pruneLocked()
	if opts.onlyWhenIdle && (q.running || len(q.pending) > 0) {
		q.mu.Unlock()
		return nil, interpreter.ErrDeferred
	}
	if opts.skipIfHigherQueued {
		for _, waiting := range q.pending {
			if waiting.priority > opts.priority {
				q.mu.Unlock()
				return nil, interpreter.ErrDeferred
			}
		}
	}
	if len(q.pending) >= q.limit {
		// 대기열이 가득 찼더라도 더 낮은 우선순위 대기 작업이 있으면 그것을 밀어내 실시간 응답을 보호한다.
		victim := -1
		for i, waiting := range q.pending {
			if waiting.priority < opts.priority {
				if victim == -1 || waiting.priority < q.pending[victim].priority ||
					(waiting.priority == q.pending[victim].priority && waiting.seq > q.pending[victim].seq) {
					victim = i
				}
			}
		}
		if victim == -1 {
			q.mu.Unlock()
			return nil, ErrQueueFull
		}
		evicted := q.pending[victim]
		copy(q.pending[victim:], q.pending[victim+1:])
		q.pending[len(q.pending)-1] = nil
		q.pending = q.pending[:len(q.pending)-1]
		evicted.result <- outcome{err: interpreter.ErrDeferred}
	}
	q.nextSeq++
	job.seq = q.nextSeq
	q.pending = append(q.pending, job)
	q.mu.Unlock()
	q.signal()

	select {
	case result := <-job.result:
		return result.value, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
