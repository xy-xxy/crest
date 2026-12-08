package server

import (
	"net"
	"sync"
	"time"
)

// acceptQueueSize bounds raw TCP connections waiting for http.Server. Draining
// the listener independently avoids mixing accept with per-connection HTTP/TLS
// initialization during a short burst. It does not cap active HTTP requests.
const acceptQueueSize = 512

type accepted struct {
	conn net.Conn
	err  error
}

type queuedListener struct {
	net.Listener
	pending     chan accepted
	handedOff   chan net.Conn // never closed; holds connections requeued across a view handoff
	stop        chan struct{}
	finished    chan struct{}
	once        sync.Once
	closeErr    error
	terminalErr error // published before pending is closed
}

func queueListener(ln net.Listener, size int) *queuedListener {
	q := &queuedListener{
		Listener:  ln,
		pending:   make(chan accepted, size),
		handedOff: make(chan net.Conn, size+maxConcurrentSniffs),
		stop:      make(chan struct{}),
		finished:  make(chan struct{}),
	}
	go q.receive()
	return q
}

func (q *queuedListener) receive() {
	defer close(q.finished)
	defer close(q.pending)
	var delay time.Duration
	for {
		conn, err := q.Listener.Accept()
		temporary := false
		if e, ok := err.(net.Error); ok {
			temporary = e.Temporary()
		}
		if err != nil && !temporary {
			q.terminalErr = err
			return
		}
		select {
		case q.pending <- accepted{conn, err}:
		case <-q.stop:
			if conn != nil {
				conn.Close()
			}
			return
		}
		if temporary {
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
			case <-q.stop:
				timer.Stop()
				return
			}
		} else {
			delay = 0
		}
	}
}

// requeue returns an unconsumed connection (such as a pre-sniffed prefixConn
// from a retiring dualProtoListener) back to the shared queue so the successor
// view serves it seamlessly. handedOff is never closed to avoid send panics; if
// the shared socket is already closing or the buffer is full, c is closed.
func (q *queuedListener) requeue(c net.Conn) {
	if c == nil {
		return
	}
	select {
	case <-q.stop:
		_ = c.Close()
		return
	default:
	}
	select {
	case <-q.stop:
		_ = c.Close()
	case q.handedOff <- c:
		select {
		case <-q.stop:
			q.drainHandedOff()
		default:
		}
	default:
		_ = c.Close()
	}
}

func (q *queuedListener) drainHandedOff() {
	for {
		select {
		case c := <-q.handedOff:
			if c != nil {
				_ = c.Close()
			}
		default:
			return
		}
	}
}

func (q *queuedListener) Accept() (net.Conn, error) { return q.accept(nil) }

// accept waits for a queued connection, prioritizing connections handed back
// across a reload ahead of newly accepted raw connections. done, when non-nil,
// ends the wait for one listenerView without closing the shared socket.
func (q *queuedListener) accept(done <-chan struct{}) (net.Conn, error) {
	select {
	case <-q.stop:
		return nil, net.ErrClosed
	case <-done:
		return nil, net.ErrClosed
	default:
	}
	select {
	case <-q.stop:
		return nil, net.ErrClosed
	case <-done:
		return nil, net.ErrClosed
	case c := <-q.handedOff:
		select {
		case <-q.stop:
			if c != nil {
				_ = c.Close()
			}
			return nil, net.ErrClosed
		case <-done:
			q.requeue(c)
			return nil, net.ErrClosed
		default:
		}
		return c, nil
	default:
	}
	select {
	case <-q.stop:
		return nil, net.ErrClosed
	case <-done:
		return nil, net.ErrClosed
	case c := <-q.handedOff:
		select {
		case <-q.stop:
			if c != nil {
				_ = c.Close()
			}
			return nil, net.ErrClosed
		case <-done:
			q.requeue(c)
			return nil, net.ErrClosed
		default:
		}
		return c, nil
	case a, ok := <-q.pending:
		if !ok {
			if q.terminalErr != nil {
				return nil, q.terminalErr
			}
			return nil, net.ErrClosed
		}
		select {
		case <-q.stop:
			if a.conn != nil {
				a.conn.Close()
			}
			return nil, net.ErrClosed
		case <-done:
			if a.conn != nil && a.err == nil {
				q.requeue(a.conn)
				return nil, net.ErrClosed
			}
		default:
		}
		return a.conn, a.err
	}
}

// view returns a listener that accepts from q's queue. Closing the view stops
// only the server using it; the socket and queued connections stay open, so a
// reload can give the same socket to the next instance with no refusal window.
func (q *queuedListener) view() *listenerView {
	return &listenerView{q: q, done: make(chan struct{})}
}

type listenerView struct {
	q    *queuedListener
	done chan struct{}
	once sync.Once
}

func (v *listenerView) Accept() (net.Conn, error) { return v.q.accept(v.done) }
func (v *listenerView) Addr() net.Addr            { return v.q.Addr() }
func (v *listenerView) Close() error {
	v.once.Do(func() { close(v.done) })
	return nil
}

func (q *queuedListener) Close() error {
	q.once.Do(func() {
		close(q.stop)
		q.closeErr = q.Listener.Close()
		<-q.finished
		q.drainHandedOff()
		for a := range q.pending {
			if a.conn != nil {
				a.conn.Close()
			}
		}
		q.drainHandedOff()
	})
	return q.closeErr
}
