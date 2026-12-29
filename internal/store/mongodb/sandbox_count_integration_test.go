//go:build integration

package mongodb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
)

func createSandboxes(t *testing.T, s *Store, ctx context.Context, prefix string, count int) (created []session.Record, refused int) {
	t.Helper()
	records, failures := make([]session.Record, count), make([]error, count)
	var wait sync.WaitGroup
	for index := range count {
		wait.Go(func() {
			records[index], _, failures[index] = s.InsertSessionIntentRecord(ctx, creationIntent(fmt.Sprint(prefix, index)), 0)
		})
	}
	wait.Wait()
	for index, err := range failures {
		var full *session.SandboxLimitError
		switch {
		case err == nil:
			created = append(created, records[index])
		case errors.As(err, &full):
			refused++
		default:
			t.Fatal(err)
		}
	}
	return created, refused
}

func TestSandboxMaximumAppliesToTheNextCreation(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	if _, err := s.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	save := func(expected int64, maximum int, want error) {
		t.Helper()
		if err := s.SaveSandboxMaximum(ctx, expected, maximum); !errors.Is(err, want) {
			t.Fatalf("save %d at revision %d: %v, want %v", maximum, expected, err, want)
		}
	}
	expect := func(want session.SandboxCount) {
		t.Helper()
		want.Ceiling = session.MaxSandboxLimit
		if count, err := s.LoadSandboxCount(ctx, "owner"); err != nil || count != want {
			t.Fatalf("count %+v, want %+v: %v", count, want, err)
		}
	}
	create := func(prefix string, count, wantCreated int) {
		t.Helper()
		if created, refused := createSandboxes(t, s, ctx, prefix, count); len(created) != wantCreated || refused != count-wantCreated {
			t.Fatalf("%s: created %d, refused %d of %d", prefix, len(created), refused, count)
		}
	}
	expect(session.SandboxCount{Maximum: session.DefaultSandboxLimit})
	save(0, 0, session.ErrInvalidSandboxMaximum)
	save(0, session.MaxSandboxLimit+1, session.ErrInvalidSandboxMaximum)

	save(0, 3, nil)
	create("first", 2, 2)
	create("last-place", 2, 1)
	expect(session.SandboxCount{Used: 3, Maximum: 3, Revision: 1})
	save(1, 4, nil)
	create("raised", 1, 1)
	save(1, 50, session.ErrSandboxCountConflict)
	save(2, 2, nil)
	expect(session.SandboxCount{Used: 4, Maximum: 2, Revision: 3})
	create("lowered", 1, 0)

	// Slots above the earlier fixed limit pass the collection's validator.
	save(3, session.MaxSandboxLimit, nil)
	slot, record := session.MaxSandboxLimit-1, creationIntent("highest-slot")
	record.DisplayIdentity, record.NamespaceSlot = &session.DisplayIdentity{Name: "highest", ColorKey: "g01", PaletteVersion: session.DisplayPaletteVersion}, &slot
	if _, _, err := s.InsertSessionIntentRecord(ctx, record, 0); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxNamesChangeOnlyNewSandboxes(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	if _, err := s.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	if setting, err := s.LoadSandboxNames(ctx, "owner"); err != nil || setting != (session.NameSetting{Set: session.DefaultNameSet}) {
		t.Fatalf("default %+v, %v", setting, err)
	}
	earlier, _ := createSandboxes(t, s, ctx, "space", 1)
	if _, err := s.SaveSandboxNames(ctx, "owner", 0, "moons"); !errors.Is(err, session.ErrUnknownNameSet) {
		t.Fatal(err)
	}
	if setting, err := s.SaveSandboxNames(ctx, "owner", 0, "nato"); err != nil || setting.Revision != 1 {
		t.Fatalf("saved %+v, %v", setting, err)
	}
	if _, err := s.SaveSandboxNames(ctx, "owner", 0, "fruits"); !errors.Is(err, session.ErrNameSettingConflict) {
		t.Fatal(err)
	}
	next, _ := createSandboxes(t, s, ctx, "nato", 1)
	if len(next) != 1 || !strings.Contains(" alpha bravo charlie delta echo ", " "+next[0].DisplayIdentity.Name+" ") {
		t.Fatalf("new sandbox %+v", next)
	}
	if kept, err := s.SessionByID(ctx, earlier[0].ID); err != nil || kept.DisplayIdentity.Name != earlier[0].DisplayIdentity.Name {
		t.Fatalf("earlier sandbox %+v, %v", kept.DisplayIdentity, err)
	}
}
