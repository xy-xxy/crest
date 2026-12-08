package server

import (
	"crypto/tls"
	"net"
	"sync"
	"time"
)

const (
	// tlsHandshakeByte is the first byte of a TLS Handshake record (ContentType 22).
	// Valid plaintext HTTP requests always begin with an ASCII method byte, never 0x16.
	tlsHandshakeByte = 0x16

	// firstByteTimeout bounds how long an accepted connection on a dual-protocol
	// (HTTP + HTTPS) port may remain idle before sending its first byte when no
	// newer connections need its sniff slot.
	firstByteTimeout = 10 * time.Second

	// handoffSniffGrace gives connections already accepted into a retiring
	// dualProtoListener's sniff set a brief window during hot reload to deliver
	// their in-flight first byte and be handed off to the successor instance,
	// while still evicting truly idle connections within ~150ms.
	handoffSniffGrace = 150 * time.Millisecond

	// maxConcurrentSniffs caps active connections waiting for their first byte.
	// When full, a newly accepted connection evicts the oldest idle sniffer (FIFO)
	// so idle slowloris connections never block normal clients.
	maxConcurrentSniffs = 128

	// hardSniffGoroutineCap provides slack above maxConcurrentSniffs so evicted
	// sniff goroutines can unwind asynchronously without unbounded goroutines.
	hardSniffGoroutineCap = maxConcurrentSniffs + 32
)

// prefixConn replays a single sniffed byte on the first non-empty Read and
// delegates all subsequent operations directly to the underlying net.Conn.
type prefixConn struct {
	net.Conn
	first byte
	used  bool
}

func newPrefixConn(raw net.Conn, first byte) *prefixConn {
	if pc, ok := raw.(*prefixConn); ok && pc.used {
		raw = pc.Conn
	}
	return &prefixConn{Conn: raw, first: first}
}

func (c *prefixConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		if !c.used {
			return 0, nil
		}
		return c.Conn.Read(p)
	}
	if !c.used {
		c.used = true
		p[0] = c.first
		return 1, nil
	}
	return c.Conn.Read(p)
}

type sniffEntry struct {
	conn    net.Conn
	prev    *sniffEntry
	next    *sniffEntry
	inList  bool
	evicted bool
}

// dualProtoListener multiplexes plain HTTP and TLS connections on a single TCP
// listener by reading the first byte of each accepted connection off the
// critical Accept path. Sniffed connections remain protocol-agnostic *prefixConn
// values in ready until Accept() hands them to http.Server, allowing unconsumed
// connections to be requeued back to the shared socket across hot reloads.
type dualProtoListener struct {
	inner    net.Listener
	sharedQ  *queuedListener
	viewDone <-chan struct{}
	qStop    <-chan struct{}
	tlsConf  *tls.Config

	sem   chan struct{}
	ready chan *prefixConn

	acceptDone chan struct{}
	acceptOnce sync.Once

	hardDone chan struct{}
	hardOnce sync.Once

	closeOnce     sync.Once
	outerCloseErr error

	mu         sync.Mutex
	handoff    bool
	hardClosed bool
	closeErr   error
	sniffHead  *sniffEntry
	sniffTail  *sniffEntry
	sniffCount int

	sniffWG   sync.WaitGroup
	watcherWG sync.WaitGroup
}

func newDualProtoListener(inner net.Listener, tlsConf *tls.Config) *dualProtoListener {
	l := &dualProtoListener{
		inner:      inner,
		tlsConf:    tlsConf.Clone(),
		sem:        make(chan struct{}, hardSniffGoroutineCap),
		ready:      make(chan *prefixConn, acceptQueueSize),
		acceptDone: make(chan struct{}),
		hardDone:   make(chan struct{}),
	}
	if v, ok := inner.(*listenerView); ok {
		l.sharedQ = v.q
		l.viewDone = v.done
		l.qStop = v.q.stop
		l.watcherWG.Add(1)
		go l.watchView(v)
	}
	l.sniffWG.Add(1)
	go l.acceptLoop()
	return l
}

func (l *dualProtoListener) watchView(v *listenerView) {
	defer l.watcherWG.Done()
	select {
	case <-v.q.stop:
		l.hardShutdown(net.ErrClosed)
		return
	case <-v.done:
		select {
		case <-v.q.stop:
			l.hardShutdown(net.ErrClosed)
			return
		default:
		}
		l.beginHandoff(net.ErrClosed)
	case <-l.hardDone:
		return
	}
	select {
	case <-v.q.stop:
		l.hardShutdown(net.ErrClosed)
	case <-l.hardDone:
	}
}

func (l *dualProtoListener) pushSniffLocked(e *sniffEntry) {
	e.prev = l.sniffTail
	e.next = nil
	e.inList = true
	if l.sniffTail != nil {
		l.sniffTail.next = e
	} else {
		l.sniffHead = e
	}
	l.sniffTail = e
	l.sniffCount++
}

func (l *dualProtoListener) removeSniffLocked(e *sniffEntry) bool {
	if !e.inList {
		return false
	}
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		l.sniffHead = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.sniffTail = e.prev
	}
	e.prev = nil
	e.next = nil
	e.inList = false
	l.sniffCount--
	return true
}

func (l *dualProtoListener) popOldestSniffLocked() *sniffEntry {
	e := l.sniffHead
	if e == nil {
		return nil
	}
	l.removeSniffLocked(e)
	e.evicted = true
	return e
}

func (l *dualProtoListener) acceptLoop() {
	defer l.sniffWG.Done()
	var delay time.Duration
	for {
		select {
		case <-l.acceptDone:
			return
		case <-l.viewDone:
			l.stopOnAcceptError(net.ErrClosed)
			return
		case <-l.qStop:
			l.hardShutdown(net.ErrClosed)
			return
		default:
		}

		select {
		case l.sem <- struct{}{}:
		case <-l.acceptDone:
			return
		case <-l.viewDone:
			l.stopOnAcceptError(net.ErrClosed)
			return
		case <-l.qStop:
			l.hardShutdown(net.ErrClosed)
			return
		}

		raw, err := l.inner.Accept()
		if err != nil {
			<-l.sem
			if ne, ok := err.(net.Error); ok && ne.Temporary() {
				if delay == 0 {
					delay = 5 * time.Millisecond
				} else {
					delay *= 2
				}
				if delay > time.Second {
					delay = time.Second
				}
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
					continue
				case <-l.acceptDone:
					timer.Stop()
					return
				}
			}
			l.stopOnAcceptError(err)
			return
		}
		delay = 0

		// Set the initial read deadline before publishing entry under l.mu so a
		// concurrent handoff or eviction deadline can never be overwritten.
		_ = raw.SetReadDeadline(time.Now().Add(firstByteTimeout))

		var evicted []*sniffEntry
		l.mu.Lock()
		if l.hardClosed {
			l.mu.Unlock()
			<-l.sem
			_ = raw.Close()
			return
		}
		if l.handoff {
			l.mu.Unlock()
			<-l.sem
			_ = raw.SetReadDeadline(time.Time{})
			l.requeueOrClose(raw)
			return
		}
		for l.sniffCount >= maxConcurrentSniffs {
			if old := l.popOldestSniffLocked(); old != nil {
				evicted = append(evicted, old)
			}
		}
		entry := &sniffEntry{conn: raw}
		l.pushSniffLocked(entry)
		l.sniffWG.Add(1)
		l.mu.Unlock()

		if len(evicted) > 0 {
			now := time.Now()
			for _, old := range evicted {
				_ = old.conn.SetReadDeadline(now)
				_ = old.conn.Close()
			}
		}

		go l.sniff(entry)
	}
}

func (l *dualProtoListener) sniff(entry *sniffEntry) {
	defer func() {
		<-l.sem
		l.sniffWG.Done()
	}()

	raw := entry.conn
	var hdr [1]byte
	n, err := raw.Read(hdr[:])

	l.mu.Lock()
	l.removeSniffLocked(entry)
	evicted := entry.evicted
	hardClosed := l.hardClosed
	handoff := l.handoff
	l.mu.Unlock()

	if evicted || hardClosed || err != nil || n == 0 {
		_ = raw.Close()
		return
	}
	_ = raw.SetReadDeadline(time.Time{})

	pc := newPrefixConn(raw, hdr[0])
	if handoff {
		l.requeueOrClose(pc)
		return
	}

	select {
	case <-l.acceptDone:
		l.requeueOrClose(pc)
		return
	case <-l.viewDone:
		l.stopOnAcceptError(net.ErrClosed)
		l.requeueOrClose(pc)
		return
	case <-l.qStop:
		l.hardShutdown(net.ErrClosed)
		_ = pc.Close()
		return
	default:
	}

	select {
	case l.ready <- pc:
		select {
		case <-l.acceptDone:
			l.flushReady()
		case <-l.viewDone:
			l.stopOnAcceptError(net.ErrClosed)
			l.flushReady()
		case <-l.qStop:
			l.hardShutdown(net.ErrClosed)
			l.flushReady()
		default:
		}
	case <-l.acceptDone:
		l.requeueOrClose(pc)
	case <-l.viewDone:
		l.stopOnAcceptError(net.ErrClosed)
		l.requeueOrClose(pc)
	case <-l.qStop:
		l.hardShutdown(net.ErrClosed)
		_ = pc.Close()
	}
}

func (l *dualProtoListener) wrapConn(pc *prefixConn) net.Conn {
	if pc.first == tlsHandshakeByte {
		return tls.Server(pc, l.tlsConf)
	}
	return pc
}

func (l *dualProtoListener) Accept() (net.Conn, error) {
	select {
	case <-l.acceptDone:
		return nil, l.err()
	case <-l.viewDone:
		l.stopOnAcceptError(net.ErrClosed)
		return nil, l.err()
	case <-l.qStop:
		l.hardShutdown(net.ErrClosed)
		return nil, l.err()
	default:
	}
	select {
	case <-l.acceptDone:
		return nil, l.err()
	case <-l.viewDone:
		l.stopOnAcceptError(net.ErrClosed)
		return nil, l.err()
	case <-l.qStop:
		l.hardShutdown(net.ErrClosed)
		return nil, l.err()
	case pc := <-l.ready:
		select {
		case <-l.acceptDone:
			l.requeueOrClose(pc)
			l.flushReady()
			return nil, l.err()
		case <-l.viewDone:
			l.stopOnAcceptError(net.ErrClosed)
			l.requeueOrClose(pc)
			l.flushReady()
			return nil, l.err()
		case <-l.qStop:
			l.hardShutdown(net.ErrClosed)
			_ = pc.Close()
			l.flushReady()
			return nil, l.err()
		default:
			return l.wrapConn(pc), nil
		}
	}
}

func (l *dualProtoListener) Addr() net.Addr {
	return l.inner.Addr()
}

func (l *dualProtoListener) Close() error {
	l.closeOnce.Do(func() {
		l.outerCloseErr = l.inner.Close()
		l.stopOnAcceptError(net.ErrClosed)
		l.sniffWG.Wait()
		l.closeHardDone()
		l.watcherWG.Wait()
	})
	return l.outerCloseErr
}

func (l *dualProtoListener) closeAcceptDone() {
	l.acceptOnce.Do(func() { close(l.acceptDone) })
}

func (l *dualProtoListener) closeHardDone() {
	l.hardOnce.Do(func() { close(l.hardDone) })
}

func (l *dualProtoListener) stopOnAcceptError(err error) {
	if l.sharedQ != nil {
		select {
		case <-l.sharedQ.stop:
			l.hardShutdown(err)
		default:
			l.beginHandoff(err)
		}
		return
	}
	l.hardShutdown(err)
}

func (l *dualProtoListener) beginHandoff(err error) {
	if l.sharedQ == nil {
		l.hardShutdown(err)
		return
	}
	select {
	case <-l.sharedQ.stop:
		l.hardShutdown(err)
		return
	default:
	}

	l.mu.Lock()
	if l.handoff || l.hardClosed {
		l.mu.Unlock()
		return
	}
	l.handoff = true
	if err == nil {
		err = net.ErrClosed
	}
	l.closeErr = err
	conns := make([]net.Conn, 0, l.sniffCount)
	for e := l.sniffHead; e != nil; e = e.next {
		conns = append(conns, e.conn)
	}
	l.closeAcceptDone()
	l.mu.Unlock()

	_ = l.inner.Close()
	deadline := time.Now().Add(handoffSniffGrace)
	for _, c := range conns {
		_ = c.SetReadDeadline(deadline)
	}
	l.flushReady()

	select {
	case <-l.sharedQ.stop:
		l.hardShutdown(net.ErrClosed)
	default:
	}
}

func (l *dualProtoListener) hardShutdown(err error) {
	l.mu.Lock()
	if l.hardClosed {
		l.mu.Unlock()
		return
	}
	l.hardClosed = true
	if !l.handoff {
		l.handoff = true
		if err == nil {
			err = net.ErrClosed
		}
		l.closeErr = err
	}
	var conns []net.Conn
	for l.sniffHead != nil {
		e := l.popOldestSniffLocked()
		conns = append(conns, e.conn)
	}
	l.closeAcceptDone()
	l.closeHardDone()
	l.mu.Unlock()

	_ = l.inner.Close()
	now := time.Now()
	for _, c := range conns {
		_ = c.SetReadDeadline(now)
		_ = c.Close()
	}
	l.flushReady()
}

func (l *dualProtoListener) requeueOrClose(c net.Conn) {
	if c == nil {
		return
	}
	l.mu.Lock()
	hard := l.hardClosed
	l.mu.Unlock()
	if !hard && l.sharedQ != nil {
		l.sharedQ.requeue(c)
		return
	}
	_ = c.Close()
}

func (l *dualProtoListener) flushReady() {
	for {
		select {
		case pc := <-l.ready:
			l.requeueOrClose(pc)
		default:
			return
		}
	}
}

func (l *dualProtoListener) err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closeErr
}

func (l *dualProtoListener) sniffLen() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sniffCount
}

func (l *dualProtoListener) readyLen() int {
	return len(l.ready)
}
