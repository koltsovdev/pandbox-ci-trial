package telegram

import "log/slog"

func (s verificationSnapshot) current(observation traceTime) bool {
	return observation.seen && (!s.getConn.seen || observation.elapsed >= s.getConn.elapsed)
}

func (s verificationSnapshot) failurePhase(status int) string {
	switch {
	case status != 0:
		return "response"
	case s.firstByte.seen:
		return "read_headers"
	case s.writeResult == traceOK:
		return "wait_headers"
	case s.gotConn.seen || s.wrote.seen:
		return "write_request"
	case s.current(s.tls.start) && (!s.tls.done.seen || s.tls.result != traceOK):
		return "tls"
	case s.proxyUsed && s.current(s.tcpConnected):
		return "proxy_connect"
	case s.current(s.dialStart):
		return "connect"
	case s.current(s.dns.start) && (!s.dns.done.seen || s.dns.result != traceOK || s.dnsV4+s.dnsV6 == 0):
		return "dns"
	case s.getConn.seen:
		return "get_connection"
	case s.proxyFailed:
		return "proxy_selection"
	default:
		return "unknown"
	}
}

func (t traceTime) appendAttr(attrs []slog.Attr, name string) []slog.Attr {
	if !t.seen {
		return attrs
	}
	return append(attrs, slog.Float64(name+"_ms", float64(t.elapsed.Microseconds())/1000))
}

func (s traceStep) appendAttrs(attrs []slog.Attr, name string) []slog.Attr {
	attrs = s.start.appendAttr(attrs, name+"_start")
	attrs = s.done.appendAttr(attrs, name+"_done")
	if s.done.seen {
		attrs = append(attrs, slog.String(name+"_result", string(s.result)))
	}
	return attrs
}

func (d traceDials) appendAttrs(attrs []slog.Attr, name string) []slog.Attr {
	if d.started == 0 && d.completed == 0 {
		return attrs
	}
	attrs = d.firstStart.appendAttr(attrs, name+"_first_start")
	attrs = d.lastDone.appendAttr(attrs, name+"_last_done")
	return append(attrs,
		slog.Int(name+"_started", d.started), slog.Int(name+"_completed", d.completed),
		slog.Int(name+"_ok", d.ok), slog.Int(name+"_timeout", d.timeouts),
		slog.Int(name+"_canceled", d.canceled), slog.Int(name+"_error", d.failed))
}

// TraceAttrs contains only fixed labels, elapsed timings, counts and flags.
// Credential operations have no associated Telegram request.
func (e ConfigureFailure) TraceAttrs() []slog.Attr {
	if e.trace == nil {
		return nil
	}
	s := e.trace
	attrs := []slog.Attr{
		slog.String("failure_phase", s.failurePhase(e.UpstreamStatus)),
		slog.Bool("proxy_selected", s.proxyUsed),
		slog.Bool("proxy_selection_observed", s.proxyObserved),
	}
	attrs = s.dns.appendAttrs(attrs, "dns")
	if s.dns.done.seen {
		attrs = append(attrs, slog.Int("dns_v4_count", s.dnsV4), slog.Int("dns_v6_count", s.dnsV6))
	}
	attrs = s.dials[familyV4].appendAttrs(attrs, "connect_v4")
	attrs = s.dials[familyV6].appendAttrs(attrs, "connect_v6")
	attrs = s.dials[familyOther].appendAttrs(attrs, "connect_other")
	attrs = s.tls.appendAttrs(attrs, "tls")
	attrs = s.gotConn.appendAttr(attrs, "got_conn")
	if s.gotConn.seen {
		attrs = append(attrs, slog.Bool("conn_reused", s.reused))
	}
	attrs = s.wrote.appendAttr(attrs, "wrote_request")
	if s.wrote.seen {
		attrs = append(attrs, slog.String("wrote_request_result", string(s.writeResult)))
	}
	return s.firstByte.appendAttr(attrs, "first_response_byte")
}
