package apiconnections

import "net/http"

type connectionProblem struct {
	revision int64
	code     string
}

const maxConnectionProblems = 256

// noteProblem keeps the outcome of a request and tells of a changed one.
func (s *Service) noteProblem(c Connection, code string) {
	if s.keepProblem(c, code) && s.observed != nil {
		s.observed()
	}
}

// keepProblem retains bounded observations for this Manager. The public
// projection only uses observations for the current credential revision, so
// one of an earlier revision counts as none. It reports whether the
// projection may have changed.
func (s *Service) keepProblem(c Connection, code string) bool {
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	before := ""
	if existing, ok := s.problems[c.ID]; ok {
		if existing.revision > c.Revision {
			return false
		}
		if existing.revision == c.Revision {
			before = existing.code
		}
	} else if code != "" && len(s.problems) >= maxConnectionProblems {
		for id := range s.problems {
			delete(s.problems, id)
			break
		}
	}
	if code == "" {
		delete(s.problems, c.ID)
	} else {
		s.problems[c.ID] = connectionProblem{revision: c.Revision, code: code}
	}
	return before != code
}

func (s *Service) public(c Connection) Connection {
	result := c.Public()
	if !result.TokenConfigured {
		return result
	}
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if problem, ok := s.problems[c.ID]; ok && problem.revision == c.Revision {
		result.State, result.Problem = ConnectedWithError, problem.code
	}
	return result
}

func (s *Service) observeResponse(c Connection, result Response) {
	if result.Outcome == "upstream_response" {
		switch {
		case result.Status < 400:
			s.noteProblem(c, "")
		case result.Status == http.StatusUnauthorized || result.Status == http.StatusForbidden:
			s.noteProblem(c, "upstream_authentication_failed")
		case result.Status == http.StatusTooManyRequests:
			s.noteProblem(c, "upstream_rate_limited")
		case result.Status >= 500:
			s.noteProblem(c, "upstream_unavailable")
		}
	} else if result.Reason == "destination_denied" {
		s.noteProblem(c, "destination_denied")
	} else {
		s.noteProblem(c, "upstream_request_failed")
	}
}
