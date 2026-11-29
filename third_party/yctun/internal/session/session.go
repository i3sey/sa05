// session: мультиплексирование TCP-потоков поверх ненадёжно-упорядоченного
// канала. Каждый Stream = одно TCP-соединение (клиент: SOCKS-клиент,
// сервер: исходящий dial). Ретрансмит — по вызову Resend() после
// переподключения даунлинк-канала; дедупликация — по per-stream seq.
package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"yctun/internal/proto"
)

const (
	MaxRecvBuf       = 2 << 20 // окно приёма (рекламируемое)
	MaxSendBuf       = 4 << 20 // предел локальной буферизации на отправку
	DataChunk        = 8 << 10 // макс. payload DATA-фрейма
	MaxStreams       = 512     // макс. одновременных стримов на сессию
	maxResendPerTick = 8       // ограничение burst при RTO/Resend против шторма
)

const (
	stOpening = 1
	stOpen    = 2
	stClosed  = 3
)

var ErrClosed = errors.New("stream closed")

type pending struct {
	seq  uint32
	data []byte
}

type Stream struct {
	id    uint32
	sess  *Session
	mu    sync.Mutex
	cond  *sync.Cond
	state int
	err   error

	// отправка
	pend     []pending
	nextSeq  uint32
	inFlight int64
	peerWin  int64

	// приём
	recvBuf      []byte
	reorder      map[uint32][]byte
	reorderBytes int64
	recvNext     uint32
	finRecv      bool
	finSent      bool

	lastAckWin   uint32
	lastActivity time.Time
	lastAckTime  time.Time
	lastResend   time.Time
}

func newStream(sess *Session, id uint32) *Stream {
	now := time.Now()
	s := &Stream{
		id:           id,
		sess:         sess,
		state:        stOpening,
		reorder:      map[uint32][]byte{},
		lastAckWin:   MaxRecvBuf,
		lastActivity: now,
		lastAckTime:  now,
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *Stream) closeLocked(err error) {
	if s.state == stClosed {
		return
	}
	s.state = stClosed
	s.err = err
	s.cond.Broadcast()
}

// Write — net.Conn-совместимая запись (блокируется при заполнении окна).
func (s *Stream) Write(b []byte) (int, error) {
	if err := s.write(b, s.sess.outCh); err != nil {
		return 0, err
	}
	return len(b), nil
}

// Read — net.Conn-совместимое чтение; EOF при FIN/закрытии.
func (s *Stream) Read(b []byte) (int, error) {
	n, eof := s.read(b)
	if n > 0 {
		return n, nil
	}
	if eof {
		return 0, io.EOF
	}
	return 0, nil
}

func (s *Stream) Close() error {
	s.mu.Lock()
	if s.state != stClosed && !s.finSent {
		s.finSent = true
		s.mu.Unlock()
		s.sess.trySend(proto.Frame{Stream: s.id, Type: proto.TypeFin})
	} else {
		s.mu.Unlock()
	}
	s.sess.remove(s.id)
	return nil
}

// Блокируется при превышении окна пира или локального буфера (backpressure).
func (s *Stream) write(data []byte, out chan<- proto.Frame) error {
	for len(data) > 0 {
		n := len(data)
		if n > DataChunk {
			n = DataChunk
		}
		s.mu.Lock()
		for s.state != stClosed && (s.peerWin <= 0 || s.inFlight >= s.peerWin || int64(len(s.pend))*DataChunk >= MaxSendBuf) {
			s.cond.Wait()
		}
		if s.state == stClosed {
			s.mu.Unlock()
			return s.errOrClosed()
		}
		chunk := append([]byte(nil), data[:n]...)
		seq := s.nextSeq
		s.nextSeq++
		s.pend = append(s.pend, pending{seq: seq, data: chunk})
		s.inFlight += int64(len(chunk))
		win := s.freeWinLocked()
		s.lastActivity = time.Now()
		s.mu.Unlock()
		select {
		case out <- proto.Frame{Stream: s.id, Type: proto.TypeData, Seq: seq, Win: win, Data: chunk}:
		case <-s.sess.done:
			return ErrClosed
		}
		data = data[n:]
	}
	return nil
}

func (s *Stream) errOrClosed() error {
	if s.err != nil {
		return s.err
	}
	return ErrClosed
}

func (s *Stream) freeWinLocked() uint32 {
	free := int64(MaxRecvBuf) - int64(len(s.recvBuf)) - s.reorderBytes
	if free < 0 {
		free = 0
	}
	if free > MaxRecvBuf {
		free = MaxRecvBuf
	}
	return uint32(free)
}

// deliverData — входящий DATA: реордеринг, доставка, (вызов из HandleFrame).
func (s *Stream) deliverData(seq uint32, data []byte) {
	s.mu.Lock()
	s.lastActivity = time.Now()
	if seq < s.recvNext {
		s.mu.Unlock() // дубль — ACK всё равно уйдёт
		return
	}
	if seq > s.recvNext {
		if _, ok := s.reorder[seq]; !ok && s.reorderBytes+int64(len(data)) <= MaxRecvBuf {
			s.reorder[seq] = data
			s.reorderBytes += int64(len(data))
		}
	} else {
		s.recvBuf = append(s.recvBuf, data...)
		s.recvNext++
		for {
			d, ok := s.reorder[s.recvNext]
			if !ok {
				break
			}
			s.recvBuf = append(s.recvBuf, d...)
			s.reorderBytes -= int64(len(d))
			delete(s.reorder, s.recvNext)
			s.recvNext++
		}
		s.cond.Broadcast()
	}
	s.mu.Unlock()
}

// ackSeq/ackWin — что вернуть пиру в ACK.
func (s *Stream) ackState() (uint32, uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seq := ^uint32(0) // no contiguous DATA received yet
	if s.recvNext > 0 {
		seq = s.recvNext - 1
	}
	win := s.freeWinLocked()
	s.lastAckWin = win
	return seq, win
}

// applyAck — обработка ACK от пира.
func (s *Stream) applyAck(seq uint32, win uint32) {
	s.mu.Lock()
	now := time.Now()
	s.lastAckTime = now
	s.lastActivity = now
	kept := s.pend[:0]
	for _, p := range s.pend {
		if seq == ^uint32(0) || p.seq > seq {
			kept = append(kept, p)
		} else {
			s.inFlight -= int64(len(p.data))
		}
	}
	s.pend = kept
	s.peerWin = int64(win)
	s.cond.Broadcast()
	s.mu.Unlock()
}

// resend возвращает копию до limit неподтверждённых DATA-фреймов (для ретрансмита).
func (s *Stream) resend(limit int) []proto.Frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.pend)
	if limit > 0 && n > limit {
		n = limit
	}
	out := make([]proto.Frame, 0, n)
	win := s.freeWinLocked()
	for i := 0; i < n; i++ {
		p := s.pend[i]
		out = append(out, proto.Frame{Stream: s.id, Type: proto.TypeData, Seq: p.seq, Win: win, Data: p.data})
	}
	return out
}

// read — данные в порядке (для записи в TCP-сокет). Блокируется.
// Возвращает (n>0, eof=false) или (0, eof=true) при FIN/закрытии.
func (s *Stream) read(b []byte) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.recvBuf) == 0 && !s.finRecv && s.state != stClosed {
		s.cond.Wait()
	}
	if len(s.recvBuf) > 0 {
		n := copy(b, s.recvBuf)
		s.recvBuf = s.recvBuf[n:]
		if len(s.recvBuf) == 0 {
			s.recvBuf = nil
		}
		s.lastActivity = time.Now()
		win := s.freeWinLocked()
		// If window opened up significantly, send an immediate window update ACK
		if (s.lastAckWin < MaxRecvBuf/2 && win >= MaxRecvBuf/2) || (s.lastAckWin == 0 && win > 0) || (win > s.lastAckWin && win-s.lastAckWin >= 512*1024) {
			s.lastAckWin = win
			if s.state != stClosed && !s.finSent {
				seq := ^uint32(0)
				if s.recvNext > 0 {
					seq = s.recvNext - 1
				}
				s.sess.trySend(proto.Frame{Stream: s.id, Type: proto.TypeAck, Seq: seq, Win: win})
			}
		}
		return n, false
	}
	return 0, true
}

// markFinRecv — FIN от пира.
func (s *Stream) markFinRecv() {
	s.mu.Lock()
	s.finRecv = true
	s.cond.Broadcast()
	s.mu.Unlock()
}

// sendFin — отправить FIN (один раз).
func (s *Stream) sendFin(out chan<- proto.Frame) {
	s.mu.Lock()
	if s.finSent || s.state == stClosed {
		s.mu.Unlock()
		return
	}
	s.finSent = true
	s.mu.Unlock()
	select {
	case out <- proto.Frame{Stream: s.id, Type: proto.TypeFin}:
	case <-s.sess.done:
	default:
	}
}

// ---------- Session ----------

type Session struct {
	mu                  sync.Mutex
	streams             map[uint32]*Stream
	nextID              uint32
	outCh               chan proto.Frame
	onOpen              func(addr string) (net.Conn, error) // только сервер
	opening             map[uint32]chan error               // только клиент
	serverPending       map[uint32]struct{}
	conns               map[uint32]net.Conn
	lastReconnectResend time.Time
	closed              bool
	done                chan struct{}
}

type OpenResult struct {
	Stream *Stream
	Err    error
}

func New(onOpen func(string) (net.Conn, error)) *Session {
	s := &Session{
		streams:       map[uint32]*Stream{},
		outCh:         make(chan proto.Frame, 4096),
		onOpen:        onOpen,
		opening:       map[uint32]chan error{},
		serverPending: map[uint32]struct{}{},
		conns:         map[uint32]net.Conn{},
		done:          make(chan struct{}),
	}
	go s.maintenanceLoop()
	return s
}

func (s *Session) Out() <-chan proto.Frame { return s.outCh }

func (s *Session) Done() <-chan struct{} { return s.done }

func (s *Session) trySend(f proto.Frame) {
	select {
	case s.outCh <- f:
	case <-s.done:
	default:
	}
}

func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	for id, st := range s.streams {
		st.mu.Lock()
		st.closeLocked(ErrClosed)
		st.mu.Unlock()
		delete(s.streams, id)
	}
	for id, conn := range s.conns {
		conn.Close()
		delete(s.conns, id)
	}
	for id, ch := range s.opening {
		select {
		case ch <- ErrClosed:
		default:
		}
		delete(s.opening, id)
	}
	s.mu.Unlock()
}

func (s *Session) maintenanceLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case now := <-ticker.C:
			s.mu.Lock()
			if s.closed {
				s.mu.Unlock()
				return
			}
			var deadStreams []*Stream
			var resendStreams []*Stream
			for _, st := range s.streams {
				st.mu.Lock()
				// 1. Idle cleanup: remove stream dead for > 90s to prevent stream limit exhaustion
				if now.Sub(st.lastActivity) > 90*time.Second {
					deadStreams = append(deadStreams, st)
				} else {
					// 2. RTO: if unacknowledged data in flight without ACK for >= 3s, retransmit
					// with a 3s cooldown so slow CDN links don't trigger a retransmission storm.
					if st.inFlight > 0 && now.Sub(st.lastAckTime) >= 3*time.Second && now.Sub(st.lastResend) >= 3*time.Second {
						st.lastResend = now
						resendStreams = append(resendStreams, st)
					}
					// 3. Wake up writer if stuck waiting for window
					if st.peerWin <= 0 || st.inFlight >= st.peerWin {
						st.cond.Broadcast()
					}
				}
				st.mu.Unlock()
			}
			s.mu.Unlock()

			for _, st := range deadStreams {
				st.mu.Lock()
				st.closeLocked(ErrClosed)
				st.mu.Unlock()
				s.remove(st.id)
			}

			for _, st := range resendStreams {
				for _, f := range st.resend(maxResendPerTick) {
					s.trySend(f)
				}
			}
		}
	}
}

// Open — клиентская сторона: открыть стрим к addr (host:port).
func (s *Session) Open(ctx context.Context, addr string) (*Stream, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	id := s.nextID + 1
	s.nextID = id
	st := newStream(s, id)
	s.streams[id] = st
	ch := make(chan error, 1)
	s.opening[id] = ch
	s.mu.Unlock()

	select {
	case s.outCh <- proto.Frame{Stream: id, Type: proto.TypeOpen, Data: []byte(addr)}:
	case <-s.done:
		s.remove(id)
		return nil, ErrClosed
	case <-ctx.Done():
		s.remove(id)
		return nil, ctx.Err()
	}

	select {
	case err := <-ch:
		if err != nil {
			s.remove(id)
			return nil, err
		}
		return st, nil
	case <-s.done:
		s.remove(id)
		return nil, ErrClosed
	case <-ctx.Done():
		s.remove(id)
		s.trySend(proto.Frame{Stream: id, Type: proto.TypeRst})
		return nil, ctx.Err()
	}
}

func (s *Session) remove(id uint32) {
	s.mu.Lock()
	if st := s.streams[id]; st != nil {
		st.mu.Lock()
		st.closeLocked(ErrClosed)
		st.mu.Unlock()
	}
	delete(s.streams, id)
	delete(s.opening, id)
	if conn := s.conns[id]; conn != nil {
		conn.Close()
		delete(s.conns, id)
	}
	s.mu.Unlock()
}

// HandleFrame — входящий от пира фрейм (вызывается транспортным слоем).
func (s *Session) HandleFrame(f proto.Frame) {
	switch f.Type {
	case proto.TypeOpen:
		if s.onOpen == nil {
			s.trySend(proto.Frame{Stream: f.Stream, Type: proto.TypeRst})
			return
		}
		s.mu.Lock()
		if s.closed || len(s.streams)+len(s.serverPending) >= MaxStreams {
			s.mu.Unlock()
			s.trySend(proto.Frame{Stream: f.Stream, Type: proto.TypeOpenErr, Data: []byte("stream limit")})
			return
		}
		if _, ok := s.streams[f.Stream]; ok {
			s.mu.Unlock()
			return
		}
		if _, ok := s.serverPending[f.Stream]; ok {
			s.mu.Unlock()
			return
		}
		s.serverPending[f.Stream] = struct{}{}
		s.mu.Unlock()
		go func() {
			conn, err := s.onOpen(string(f.Data))
			s.mu.Lock()
			delete(s.serverPending, f.Stream)
			closed := s.closed
			if err == nil && !closed {
				st := newStream(s, f.Stream)
				st.peerWin = MaxRecvBuf
				s.streams[f.Stream] = st
				s.conns[f.Stream] = conn
				s.mu.Unlock()
				s.trySend(proto.Frame{Stream: f.Stream, Type: proto.TypeOpenOK, Win: uint32(MaxRecvBuf)})
				s.runPumps(st, conn)
				return
			}
			s.mu.Unlock()
			if conn != nil {
				conn.Close()
			}
			if !closed {
				s.trySend(proto.Frame{Stream: f.Stream, Type: proto.TypeOpenErr, Data: []byte("connect failed")})
			}
		}()

	case proto.TypeOpenOK:
		s.mu.Lock()
		st := s.streams[f.Stream]
		ch := s.opening[f.Stream]
		delete(s.opening, f.Stream)
		if st != nil {
			st.mu.Lock()
			st.state = stOpen
			if f.Win > 0 {
				st.peerWin = int64(f.Win)
			} else {
				st.peerWin = MaxRecvBuf
			}
			st.cond.Broadcast()
			st.mu.Unlock()
		}
		s.mu.Unlock()
		if ch != nil {
			select {
			case ch <- nil:
			default:
			}
		}

	case proto.TypeOpenErr:
		s.mu.Lock()
		st := s.streams[f.Stream]
		ch := s.opening[f.Stream]
		delete(s.opening, f.Stream)
		if st != nil {
			st.mu.Lock()
			st.closeLocked(fmt.Errorf("open failed: %s", string(f.Data)))
			st.mu.Unlock()
		}
		s.mu.Unlock()
		if ch != nil {
			select {
			case ch <- fmt.Errorf("open failed: %s", string(f.Data)):
			default:
			}
		}

	case proto.TypeData:
		if len(f.Data) > DataChunk {
			return
		}
		s.mu.Lock()
		st := s.streams[f.Stream]
		s.mu.Unlock()
		if st == nil {
			s.trySend(proto.Frame{Stream: f.Stream, Type: proto.TypeRst})
			return
		}
		st.deliverData(f.Seq, f.Data)
		ackSeq, ackWin := st.ackState()
		s.trySend(proto.Frame{Stream: f.Stream, Type: proto.TypeAck, Seq: ackSeq, Win: ackWin})

	case proto.TypeAck:
		s.mu.Lock()
		st := s.streams[f.Stream]
		s.mu.Unlock()
		if st != nil {
			st.applyAck(f.Seq, f.Win)
		}

	case proto.TypeFin:
		s.mu.Lock()
		st := s.streams[f.Stream]
		s.mu.Unlock()
		if st != nil {
			st.markFinRecv()
		}

	case proto.TypeRst:
		s.mu.Lock()
		st := s.streams[f.Stream]
		s.mu.Unlock()
		if st != nil {
			st.mu.Lock()
			st.closeLocked(ErrClosed)
			st.mu.Unlock()
		}
	}
}

// Resend — переслать неподтверждённые DATA (после обрыва даунлинка), с защитой от шторма.
func (s *Session) Resend() {
	now := time.Now()
	s.mu.Lock()
	if s.closed || now.Sub(s.lastReconnectResend) < 2*time.Second {
		s.mu.Unlock()
		return
	}
	s.lastReconnectResend = now
	streams := make([]*Stream, 0, len(s.streams))
	for _, st := range s.streams {
		streams = append(streams, st)
	}
	s.mu.Unlock()
	for _, st := range streams {
		for _, f := range st.resend(maxResendPerTick) {
			s.trySend(f)
		}
	}
}

// runPumps — два насоса на стрим (обе стороны одинаковы).
func (s *Session) runPumps(st *Stream, conn net.Conn) {
	var pumps sync.WaitGroup
	pumps.Add(2)
	go func() {
		pumps.Wait()
		s.remove(st.id)
	}()
	// app -> сеть
	go func() {
		defer func() {
			conn.Close()
			st.mu.Lock()
			st.closeLocked(io.EOF)
			st.mu.Unlock()
			pumps.Done()
		}()
		buf := make([]byte, 32<<10)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				if werr := st.write(buf[:n], s.outCh); werr != nil {
					return
				}
			}
			if err != nil {
				st.sendFin(s.outCh)
				return
			}
		}
	}()
	// сеть -> app
	go func() {
		defer func() {
			conn.Close()
			st.mu.Lock()
			st.closeLocked(io.EOF)
			st.mu.Unlock()
			pumps.Done()
		}()
		buf := make([]byte, 32<<10)
		for {
			n, eof := st.read(buf)
			if n > 0 {
				if _, err := conn.Write(buf[:n]); err != nil {
					return
				}
			}
			if eof {
				return
			}
		}
	}()
}

// NumStreams — серверная гигиена: закрыть стримы без активности.
func (s *Session) NumStreams() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams)
}
