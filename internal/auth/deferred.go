package auth

import (
	"context"
	"errors"
)

// DeferredAccess records revocation boundaries for an already authenticated
// command. It carries no credential and cannot authorize a new request.
type DeferredAccess struct {
	Version    int64  `bson:"session_version"`
	Generation int64  `bson:"factor_generation"`
	DeviceID   string `bson:"device_id,omitempty"`
	Epoch      string `bson:"device_epoch,omitempty"`
}

func (p Principal) DeferredAccess() DeferredAccess {
	a := DeferredAccess{Version: p.Owner.SessionVersion}
	if p.Owner.MFA != nil {
		a.Generation = p.Owner.MFA.Generation
	}
	if p.Device != nil {
		a.DeviceID = p.Device.ID
		a.Epoch = p.Device.DeviceEpoch
	}
	return a
}

// CheckDeferredAccess honors sign-out and expiry differently from revocation.
// A transient error means the runner must wait for confirmation.
func (s *Service) CheckDeferredAccess(ctx context.Context, ownerID string, a DeferredAccess) (string, error) {
	owner, err := s.repository.OwnerByID(ctx, ownerID)
	if errors.Is(err, ErrNotFound) {
		return "credentials_changed", nil
	}
	if err != nil {
		return "", err
	}
	var generation int64
	if owner.MFA != nil {
		generation = owner.MFA.Generation
	}
	if owner.ID != ownerID || owner.SetupState != SetupActive || owner.SessionVersion != a.Version || generation != a.Generation {
		return "credentials_changed", nil
	}
	if a.DeviceID == "" {
		return "", nil
	}
	if owner.MobileDeviceEpoch == "" || owner.MobileDeviceEpoch != a.Epoch {
		return "device_revoked", nil
	}
	if s.mobile == nil {
		return "", errMobileUnavailable
	}
	device, err := s.mobile.MobileDeviceByID(ctx, a.DeviceID)
	if errors.Is(err, ErrNotFound) {
		return "device_missing", nil
	}
	if err != nil {
		return "", err
	}
	if device.OwnerID != ownerID || device.ID != a.DeviceID || device.DeviceEpoch != a.Epoch || device.SessionVersion != a.Version || device.FactorGeneration != a.Generation ||
		(device.RevokedAt != nil && device.RevokedReason != MobileRevokedSelf) {
		return "device_revoked", nil
	}
	return "", nil
}
