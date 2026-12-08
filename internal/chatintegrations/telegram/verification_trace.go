package telegram

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http/httptrace"
	"net/netip"
	"sync"
	"time"
)

type traceOutcome string

const (
	traceOK       traceOutcome = "ok"
	traceTimeout  traceOutcome = "timeout"
	traceCanceled traceOutcome = "canceled"
	traceError    traceOutcome = "error"
)

func traceResult(err error) traceOutcome {
	var network net.Error
	switch {
	case err == nil:
		return traceOK
	case errors.Is(err, context.Canceled):
		return traceCanceled
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return traceTimeout
	default:
		return traceError
	}
}

type traceTime struct {
	elapsed time.Duration
	seen    bool
}

func observedAt(elapsed time.Duration) traceTime {
	return traceTime{elapsed: elapsed, seen: true}
}

type traceStep struct {
	start, done traceTime
	result      traceOutcome
}

type ipFamily uint8

const (
	familyOther ipFamily = iota
	familyV4
	familyV6
	familyCount
)

func dialFamily(address string) ipFamily {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return familyOther
	}
	addr, err := netip.ParseAddr(host)
	switch {
	case err != nil:
		return familyOther
	case addr.Unmap().Is4():
		return familyV4
	default:
		return familyV6
	}
}

// Connect callbacks can overlap during IPv4/IPv6 fallback. Aggregate by
// family so the snapshot has fixed size and needs no address-based matching.
type traceDials struct {
	firstStart, lastDone                               traceTime
	started, completed, ok, timeouts, canceled, failed int
}

func (d *traceDials) start(elapsed time.Duration) {
	if !d.firstStart.seen {
		d.firstStart = observedAt(elapsed)
	}
	d.started++
}

func (d *traceDials) done(elapsed time.Duration, result traceOutcome) {
	d.lastDone = observedAt(elapsed)
	d.completed++
	switch result {
	case traceOK:
		d.ok++
	case traceTimeout:
		d.timeouts++
	case traceCanceled:
		d.canceled++
	default:
		d.failed++
	}
}

type verificationSnapshot struct {
	dns, tls                         traceStep
	dnsV4, dnsV6                     int
	dials                            [familyCount]traceDials
	getConn, dialStart, tcpConnected traceTime
	gotConn, firstByte               traceTime
	reused                           bool
	wrote                            traceTime
	writeResult                      traceOutcome
	proxyObserved, proxyUsed         bool
	proxyFailed                      bool
}

type verificationTrace struct {
	started time.Time
	mu      sync.Mutex
	frozen  bool
	data    verificationSnapshot
}

func (t *verificationTrace) record(update func(*verificationSnapshot, time.Duration)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.frozen {
		update(&t.data, time.Since(t.started))
	}
}

func (t *verificationTrace) snapshot() verificationSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.frozen = true
	return t.data
}

func (t *verificationTrace) dnsDone(info httptrace.DNSDoneInfo) {
	v4, v6 := 0, 0
	for _, addr := range info.Addrs {
		if addr.IP.To4() != nil {
			v4++
		} else if addr.IP.To16() != nil {
			v6++
		}
	}
	result := traceResult(info.Err)
	t.record(func(s *verificationSnapshot, elapsed time.Duration) {
		s.dns.done = observedAt(elapsed)
		s.dns.result = result
		s.dnsV4, s.dnsV6 = v4, v6
	})
}

func (t *verificationTrace) connectDone(_ string, address string, err error) {
	family, result := dialFamily(address), traceResult(err)
	t.record(func(s *verificationSnapshot, elapsed time.Duration) {
		s.dials[family].done(elapsed, result)
		if result == traceOK {
			s.tcpConnected = observedAt(elapsed)
		}
	})
}

func (t *verificationTrace) hooks() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GetConn: func(_ string) {
			t.record(func(s *verificationSnapshot, elapsed time.Duration) {
				// A transparent retry may acquire another connection.
				s.getConn = observedAt(elapsed)
				s.gotConn, s.wrote, s.firstByte = traceTime{}, traceTime{}, traceTime{}
				s.reused, s.writeResult = false, ""
			})
		},
		DNSStart: func(httptrace.DNSStartInfo) {
			t.record(func(s *verificationSnapshot, elapsed time.Duration) {
				s.dns = traceStep{start: observedAt(elapsed)}
				s.dnsV4, s.dnsV6 = 0, 0
			})
		},
		DNSDone: t.dnsDone,
		ConnectStart: func(_, address string) {
			family := dialFamily(address)
			t.record(func(s *verificationSnapshot, elapsed time.Duration) {
				s.dialStart = observedAt(elapsed)
				s.dials[family].start(elapsed)
			})
		},
		ConnectDone: t.connectDone,
		TLSHandshakeStart: func() {
			t.record(func(s *verificationSnapshot, elapsed time.Duration) {
				s.tls = traceStep{start: observedAt(elapsed)}
			})
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			result := traceResult(err)
			t.record(func(s *verificationSnapshot, elapsed time.Duration) {
				s.tls.done, s.tls.result = observedAt(elapsed), result
			})
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.record(func(s *verificationSnapshot, elapsed time.Duration) {
				s.gotConn, s.reused = observedAt(elapsed), info.Reused
			})
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			result := traceResult(info.Err)
			t.record(func(s *verificationSnapshot, elapsed time.Duration) {
				s.wrote, s.writeResult = observedAt(elapsed), result
			})
		},
		GotFirstResponseByte: func() {
			t.record(func(s *verificationSnapshot, elapsed time.Duration) { s.firstByte = observedAt(elapsed) })
		},
	}
}
