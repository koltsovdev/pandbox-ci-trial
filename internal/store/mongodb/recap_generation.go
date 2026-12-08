package mongodb

import (
	"context"
	"errors"
	"hash/fnv"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type recapGenerationGates struct {
	keys    [64]sync.Mutex
	active  sync.Map // sandbox ID -> *recapGeneration
	headers sync.Map // sandbox ID -> map[*recapHeaderDispatch]struct{}, guarded by its sandbox key
}

type recapGeneration struct {
	cancel  context.CancelFunc
	targets map[string]bool
}

func (s *Store) lockRecap(sandboxID string) func() {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(sandboxID))
	gate := &s.recaps.keys[hash.Sum32()%uint32(len(s.recaps.keys))]
	gate.Lock()
	return gate.Unlock
}

// BeginRecapGeneration rechecks the settings under the same guard as Off.
// Inference runs outside the guard. An Off invalidates its own target and
// cancels inference only when none of the original targets can still use it.
func (s *Store) BeginRecapGeneration(ctx context.Context, sandbox session.Record, tabs []*terminal.Record) (context.Context, func(), error) {
	unlock := s.lockRecap(sandbox.ID)
	defer unlock()
	if _, active := s.recaps.active.Load(sandbox.ID); active {
		return nil, nil, nil
	}
	check, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	targets, err := s.currentRecapTargets(check, sandbox, tabs)
	if err != nil || len(targets) == 0 {
		return nil, nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	run := &recapGeneration{cancel: cancel, targets: targets}
	s.recaps.active.Store(sandbox.ID, run)
	return runCtx, func() {
		cancel()
		s.recaps.active.CompareAndDelete(sandbox.ID, run)
	}, nil
}

func (s *Store) currentRecapTargets(ctx context.Context, sandbox session.Record, tabs []*terminal.Record) (map[string]bool, error) {
	projection := options.FindOne().SetProjection(bson.M{"_id": 1})
	targets := make(map[string]bool, len(tabs))
	if err := s.lifecycleCollection().FindOne(ctx, recapSandboxFilter(sandbox), projection).Err(); err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, err
	}
	for _, tab := range tabs {
		if tab == nil {
			targets[""] = true
			continue
		}
		err := s.database.Collection(TerminalsCollection).FindOne(ctx, recapTerminalFilter(sandbox, *tab), projection).Err()
		switch {
		case err == nil:
			targets[tab.ID] = true
		case !errors.Is(err, mongo.ErrNoDocuments):
			return nil, err
		}
	}
	return targets, nil
}

// Called with the sandbox's recap guard held.
func (s *Store) cancelRecapTarget(sandbox, id string) {
	value, ok := s.recaps.active.Load(sandbox)
	if !ok {
		return
	}
	run := value.(*recapGeneration)
	delete(run.targets, id)
	if len(run.targets) == 0 {
		run.cancel()
	}
}
