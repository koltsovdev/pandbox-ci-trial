package apiconnections

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// Only a browser moves a saved token to another address. A device sends the
// token, and a caller nobody checks writes nothing at all.
func TestCallerRules(t *testing.T) {
	const moved = "https://other.example/"
	refused := errors.New("revoked")
	for name, test := range map[string]struct {
		by                       Caller
		move, moveWithToken, any error
	}{
		"browser":               {Browser(), nil, nil, nil},
		"device":                {Device(func(context.Context) error { return nil }), ErrTokenRequired, nil, nil},
		"revoked device":        {Device(func(context.Context) error { return refused }), ErrTokenRequired, refused, refused},
		"device without checks": {Device(nil), ErrTokenRequired, errNobody, errNobody},
		"nobody":                {Caller{}, ErrTokenRequired, errNobody, errNobody},
	} {
		for change, step := range map[string]struct {
			run  func(*Service, Connection) error
			want error
		}{
			"another address": {func(s *Service, c Connection) error {
				_, err := s.Save(t.Context(), test.by, c.ID, Input{Name: c.Name, BaseURL: moved, ExpectedRevision: c.Revision})
				return err
			}, test.move},
			"another address with its token": {func(s *Service, c Connection) error {
				_, err := s.Save(t.Context(), test.by, c.ID, Input{Name: c.Name, BaseURL: moved, Token: new("new"), ExpectedRevision: c.Revision})
				return err
			}, test.moveWithToken},
			"another name": {func(s *Service, c Connection) error {
				_, err := s.Save(t.Context(), test.by, c.ID, Input{Name: "Renamed", BaseURL: c.BaseURL, ExpectedRevision: c.Revision})
				return err
			}, test.any},
			"a new connection": {func(s *Service, _ Connection) error {
				_, err := s.Save(t.Context(), test.by, "", Input{Name: "New", BaseURL: moved, Token: new("new")})
				return err
			}, test.any},
			"disconnection": {func(s *Service, c Connection) error {
				_, err := s.Disconnect(t.Context(), test.by, c.ID, c.Revision)
				return err
			}, test.any},
			"deletion": {func(s *Service, c Connection) error {
				return s.Delete(t.Context(), test.by, c.ID, c.Revision)
			}, test.any},
		} {
			service, store := fixtureService(t)
			saved := savedConnection(t, service, "https://api.example/")
			before, err := store.ListAPIConnections(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if err := step.run(service, saved); !errors.Is(err, step.want) {
				t.Errorf("%s, %s = %v, want %v", name, change, err, step.want)
			}
			after, err := store.ListAPIConnections(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if reflect.DeepEqual(before, after) != (step.want != nil) {
				t.Errorf("%s, %s: stored %+v, was %+v", name, change, after, before)
			}
		}
	}
}
