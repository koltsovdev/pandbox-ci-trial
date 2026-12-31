package session

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// EnvironmentProbeOwner is reserved for Manager-owned profile confirmation.
const EnvironmentProbeOwner = "internal-environment-probe"

// EnvironmentProbeScope binds the ordinary session key to the Manager that
// created it. A successor can recognize abandoned probes from session records
// alone, without recovering the confirmation attempt.
type EnvironmentProbeScope struct {
	InstallationID string
	Generation     int64
}

var probeSessionID = regexp.MustCompile(`^[a-f0-9]{24}$`)

func (p EnvironmentProbeScope) orphaned(r Record) bool {
	generation := p.probeGeneration(r)
	return generation > 0 && generation < p.Generation
}

func (p EnvironmentProbeScope) probeGeneration(r Record) int64 {
	if p.InstallationID == "" || r.OwnerID != EnvironmentProbeOwner || !probeSessionID.MatchString(r.ID) ||
		r.Lifecycle.Provision.OperationID != "provision-"+r.ID {
		return 0
	}
	key, ok := strings.CutPrefix(r.IdempotencyKey, "environment-probe."+p.InstallationID+".")
	if !ok {
		return 0
	}
	generation, nonce, ok := strings.Cut(key, ".")
	n, err := strconv.ParseInt(generation, 10, 64)
	if !ok || err != nil || generation != strconv.FormatInt(n, 10) || n < 1 || !probeSessionID.MatchString(nonce) {
		return 0
	}
	return n
}

func probeDeletionAccepted(record Record) bool {
	lifecycle := record.Lifecycle
	return record.Status == StateDeleted ||
		lifecycle.PendingDelete != nil && lifecycle.PendingDelete.Force && lifecycle.PendingDelete.OperationID != "" ||
		lifecycle.Delete != nil && lifecycle.Delete.Force && !lifecycle.Delete.RequestedAt.IsZero() &&
			lifecycle.Delete.OperationID != "" && lifecycle.Delete.Step.Valid()
}

// acceptEnvironmentProbeDeletion uses the ordinary delete admission write and
// leaves resource removal to the controller. A reply can race with an
// automatic cleanup or a rejected close. Confirm the stored explicit delete
// before returning, without waiting for Docker.
func (s *Service) acceptEnvironmentProbeDeletion(ctx context.Context, record Record) error {
	ctx, release := s.guardMutation(ctx)
	defer release()
	controller, err := s.lifecycleController()
	if err != nil {
		return err
	}
	for range 3 {
		if record.OwnerID != EnvironmentProbeOwner {
			return ErrNotFound
		}
		if probeDeletionAccepted(record) {
			controller.Notify(record.ID)
			return nil
		}
		operation, err := s.requestDeletion(ctx, record, DeleteOptions{Force: true})
		current, readErr := s.Get(ctx, EnvironmentProbeOwner, record.ID)
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		if probeDeletionAccepted(current) {
			controller.Notify(current.ID)
			if err == nil && operation != "" {
				controller.audit(LifecycleObservation{Action: "delete_accepted", SessionID: current.ID, OperationID: operation, Outcome: "accepted"})
			}
			return nil
		}
		if err != nil && !errors.Is(err, ErrOperationPending) && !errors.Is(err, ErrSessionBusy) {
			return err
		}
		record = current
	}
	return errors.New("environment confirmation deletion was not durably accepted")
}
