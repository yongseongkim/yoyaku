package phonebridge

import (
	"context"
	"errors"
	"sync"
	"time"
)

// LocalPhone은 WebSocket이나 별도 포트 없이 한 Go 프로세스 안에서 전화선의 8 kHz PCMU 송수신을 흉내 낸다.
// Bridge의 PhoneSink를 직접 구현하고, 인바운드 PCMU 프레임은 20 ms 간격으로 Bridge.ReceivePhonePCMU를 호출한다.
type LocalPhone struct {
	ctx       context.Context
	cancel    context.CancelFunc
	onInbound func([]byte) error
	onMark    func(string)
	framePace time.Duration

	mu        sync.Mutex
	playUntil time.Time
	marks     map[string]*time.Timer
	inboundCh chan []byte
	closed    bool
	wg        sync.WaitGroup
}

// LocalPhoneOptions는 단일 노드 전화 회선 시뮬레이터의 타이밍을 설정한다.
type LocalPhoneOptions struct {
	// FramePace는 인바운드 160바이트(20 ms) 프레임 공급 간격이다. 0이면 실제 전화와 같은 20 ms를 쓴다.
	FramePace time.Duration
	// OutboundPlaybackScale은 송출 오디오 재생 대기 시간 배율이다. 0이면 1.0(실시간)을 쓴다.
	OutboundPlaybackScale float64
}

// NewLocalPhone은 단일 노드 전화선 인스턴스를 만들고 인바운드 20 ms 송출 루프를 시작한다.
func NewLocalPhone(parent context.Context, onInbound func([]byte) error, onMark func(string), opts LocalPhoneOptions) *LocalPhone {
	ctx, cancel := context.WithCancel(parent)
	pace := opts.FramePace
	if pace == 0 {
		pace = 20 * time.Millisecond
	}
	p := &LocalPhone{
		ctx:       ctx,
		cancel:    cancel,
		onInbound: onInbound,
		onMark:    onMark,
		framePace: pace,
		marks:     map[string]*time.Timer{},
		inboundCh: make(chan []byte, 4000), // 최대 약 80초 분량의 20 ms 프레임
	}
	p.wg.Add(1)
	go p.inboundLoop()
	return p
}

// InjectPCMU는 8 kHz PCMU 오디오를 160바이트(20 ms) 프레임으로 쪼개 전화선 인바운드 큐에 넣는다.
func (p *LocalPhone) InjectPCMU(pcmu []byte) error {
	if len(pcmu) == 0 {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("phone line is closed")
	}
	p.mu.Unlock()

	count := (len(pcmu) + 159) / 160
	if cap(p.inboundCh)-len(p.inboundCh) < count {
		return errors.New("phone inbound audio queue is full")
	}
	for off := 0; off < len(pcmu); off += 160 {
		end := off + 160
		if end > len(pcmu) {
			end = len(pcmu)
		}
		frame := append([]byte(nil), pcmu[off:end]...)
		select {
		case p.inboundCh <- frame:
		case <-p.ctx.Done():
			return p.ctx.Err()
		}
	}
	return nil
}

// SendPCMU는 브리지에서 송출한 8 kHz PCMU 프레임을 받아 전화 재생 예정 시각(8,000 바이트/초)을 누적한다.
func (p *LocalPhone) SendPCMU(pcmu []byte) error {
	if len(pcmu) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("phone line is closed")
	}
	now := time.Now()
	if p.playUntil.Before(now) {
		p.playUntil = now
	}
	p.playUntil = p.playUntil.Add(time.Duration(len(pcmu)) * time.Second / 8000)
	return nil
}

// SendMark는 누적된 아웃바운드 오디오 재생이 끝나는 시점에 mark 확인 콜백을 예약한다.
func (p *LocalPhone) SendMark(name string) error {
	if name == "" {
		return errors.New("empty mark name")
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("phone line is closed")
	}
	delay := time.Until(p.playUntil)
	if delay < 0 {
		delay = 0
	}
	timer := time.AfterFunc(delay, func() {
		p.mu.Lock()
		_, exists := p.marks[name]
		if exists {
			delete(p.marks, name)
		}
		closed := p.closed
		p.mu.Unlock()
		if exists && !closed && p.onMark != nil {
			p.onMark(name)
		}
	})
	p.marks[name] = timer
	p.mu.Unlock()
	return nil
}

// SendClear는 예약된 재생 버퍼와 대기 중인 mark 타이머를 즉시 비운다.
func (p *LocalPhone) SendClear() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.playUntil = time.Now()
	for name, timer := range p.marks {
		timer.Stop()
		delete(p.marks, name)
	}
	return nil
}

// Close는 전화선을 닫고 모든 타이머와 인바운드 루프를 정리한다.
func (p *LocalPhone) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	for name, timer := range p.marks {
		timer.Stop()
		delete(p.marks, name)
	}
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
}

func (p *LocalPhone) inboundLoop() {
	defer p.wg.Done()
	if p.framePace < 0 {
		for {
			select {
			case <-p.ctx.Done():
				return
			case frame := <-p.inboundCh:
				if p.onInbound != nil {
					_ = p.onInbound(frame)
				}
			}
		}
	}
	ticker := time.NewTicker(p.framePace)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
			select {
			case frame := <-p.inboundCh:
				if p.onInbound != nil {
					_ = p.onInbound(frame)
				}
			default:
			}
		}
	}
}
