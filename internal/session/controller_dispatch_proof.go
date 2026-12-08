package session

import (
	"context"
	"errors"
	"time"
)

func (c *Controller) rememberNoDispatchProof(sessionID string, proof ProvisioningNoDispatchProof) {
	c.dispatchProofMu.Lock()
	defer c.dispatchProofMu.Unlock()
	if c.dispatchProofs == nil {
		c.dispatchProofs = map[string]ProvisioningNoDispatchProof{}
	}
	c.dispatchProofs[sessionID] = proof
}

func (c *Controller) pendingNoDispatchProof(sessionID string) (ProvisioningNoDispatchProof, bool) {
	c.dispatchProofMu.Lock()
	defer c.dispatchProofMu.Unlock()
	proof, found := c.dispatchProofs[sessionID]
	return proof, found
}

func (c *Controller) forgetNoDispatchProof(sessionID string) {
	c.dispatchProofMu.Lock()
	defer c.dispatchProofMu.Unlock()
	delete(c.dispatchProofs, sessionID)
}

func sameNoDispatchProof(left, right ProvisioningNoDispatchProof) bool {
	return left.OperationID == right.OperationID && left.Step == right.Step && left.Attempt == right.Attempt && left.OwnerGeneration == right.OwnerGeneration && left.ProvenAt.Equal(right.ProvenAt)
}

func (c *Controller) resolvePendingNoDispatchProof(sessionID string) (bool, error) {
	proof, found := c.pendingNoDispatchProof(sessionID)
	if !found {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	record, err := c.repository.SessionByID(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return c.resolveNoDispatchProof(record, proof)
}

func (c *Controller) resolveNoDispatchProof(record Record, proof ProvisioningNoDispatchProof) (bool, error) {
	durable := record.Lifecycle.Provision.NoDispatchProof
	if durable != nil && sameNoDispatchProof(*durable, proof) {
		c.forgetNoDispatchProof(record.ID)
		return true, nil
	}
	if !c.ownsNoDispatchMarker(record, proof) {
		c.forgetNoDispatchProof(record.ID)
		return false, nil
	}
	return c.persistNoDispatchProof(record, proof)
}

func (c *Controller) ownsNoDispatchMarker(record Record, proof ProvisioningNoDispatchProof) bool {
	provision := record.Lifecycle.Provision
	return record.Lifecycle.OwnerGeneration == c.generation && proof.OwnerGeneration == c.generation &&
		provision.OperationID == proof.OperationID && provision.Step == proof.Step &&
		((provision.DispatchAttempts == proof.Attempt && provision.UncertainStep == proof.Step) ||
			(provision.DispatchAttempts == proof.Attempt-1 && provision.UncertainStep == ""))
}

func (c *Controller) persistNoDispatchProof(record Record, proof ProvisioningNoDispatchProof) (bool, error) {
	patch := noDispatchProofPatch(record, proof, c.now().UTC())
	updated, applied, err := c.commit(record, proof.OperationID, patch)
	if err != nil {
		return false, err
	}
	if !applied {
		return false, errors.New("no-dispatch proof write was not confirmed")
	}
	c.completeNoDispatchProof(updated, proof)
	return true, nil
}

func noDispatchProofPatch(record Record, proof ProvisioningNoDispatchProof, next time.Time) LifecyclePatch {
	lifecycle := record.Lifecycle.Clone()
	// A negative read can precede the delayed marker commit. This CAS consumes
	// that marker's attempt and fences its old revision, or conflicts with it;
	// only a confirmed write/read-back may retire the live executor's proof.
	lifecycle.Provision.DispatchAttempts = proof.Attempt
	lifecycle.Provision.NoDispatchProof = &proof
	lifecycle.Provision.UncertainStep = ""
	lifecycle.NextAttemptAt = &next
	return LifecyclePatch{Lifecycle: lifecycle}
}

func (c *Controller) completeNoDispatchProof(record Record, proof ProvisioningNoDispatchProof) {
	c.forgetNoDispatchProof(record.ID)
	c.logger.Info("lifecycle dispatch not sent", "event", "lifecycle_no_dispatch_proven", "session_id", record.ID, "operation_id", proof.OperationID, "manager_generation", c.generation, "stage", proof.Step, "attempt", proof.Attempt, "outcome", "confirmed")
	c.audit(LifecycleObservation{Action: "lifecycle_no_dispatch_proven", SessionID: record.ID, OperationID: proof.OperationID, Step: string(proof.Step), Outcome: "confirmed", Attempt: proof.Attempt})
	c.Notify(record.ID)
}
