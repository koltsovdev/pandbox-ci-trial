//go:build integration

package mongodb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/pquerna/otp/totp"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const mobileIntegrationPassword = "correct horse battery staple"

type mobileIntegration struct {
	ctx      context.Context
	store    *Store
	a, b     *auth.Service
	totpKey  string
	recovery []string
}

func newMobileIntegration(t *testing.T) mobileIntegration {
	t.Helper()
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	// Two services over one database model two backends.
	a, _ := auth.NewServiceWithCipher(store, cipher)
	b, _ := auth.NewServiceWithCipher(store, cipher)
	bootstrap, err := a.Bootstrap(ctx, "mobile-owner")
	if err != nil {
		t.Fatal(err)
	}
	limited, err := a.Login(ctx, bootstrap.Username, bootstrap.TemporaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	login, err := a.SetInitialPassword(ctx, limited.GrantToken, mobileIntegrationPassword, mobileIntegrationPassword)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: login.Token})
	principal, err := a.AuthenticatePrincipal(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := a.BeginMFASetup(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := totp.GenerateCode(setup.ManualKey, time.Now())
	activation, err := a.ConfirmMFASetup(ctx, principal, code)
	if err != nil {
		t.Fatal(err)
	}
	return mobileIntegration{ctx: ctx, store: store, a: a, b: b, totpKey: setup.ManualKey, recovery: activation.RecoveryCodes}
}

func mobileInput(code, recovery string) auth.MobileLoginInput {
	return auth.MobileLoginInput{Username: "mobile-owner", Password: mobileIntegrationPassword, Code: code, RecoveryCode: recovery, DeviceName: "iPhone", Platform: auth.MobilePlatformIOS}
}

// race starts both calls together and returns their errors.
func race(first, second func() error) [2]error {
	var results [2]error
	start := make(chan struct{})
	var wait sync.WaitGroup
	for i, call := range []func() error{first, second} {
		wait.Add(1)
		go func(index int, call func() error) {
			defer wait.Done()
			<-start
			results[index] = call()
		}(i, call)
	}
	close(start)
	wait.Wait()
	return results
}

func TestMobileFactorsAreSingleUseAcrossBrowserAndPhone(t *testing.T) {
	m := newMobileIntegration(t)
	code, _ := totp.GenerateCode(m.totpKey, time.Now().Add(30*time.Second))
	challenge, err := m.a.Login(m.ctx, "mobile-owner", mobileIntegrationPassword)
	if err != nil {
		t.Fatal(err)
	}
	results := race(
		func() error { _, err := m.a.CompleteLoginMFA(m.ctx, challenge.GrantToken, code); return err },
		func() error { _, err := m.b.MobileLogin(m.ctx, mobileInput(code, "")); return err },
	)
	exactlyOneAuthSuccess(t, results)

	challenge, err = m.a.Login(m.ctx, "mobile-owner", mobileIntegrationPassword)
	if err != nil {
		t.Fatal(err)
	}
	results = race(
		func() error { _, err := m.a.CompleteLoginMFA(m.ctx, challenge.GrantToken, m.recovery[0]); return err },
		func() error { _, err := m.b.MobileLogin(m.ctx, mobileInput("", m.recovery[0])); return err },
	)
	exactlyOneAuthSuccess(t, results)

	results = race(
		func() error { _, err := m.a.MobileLogin(m.ctx, mobileInput("", m.recovery[1])); return err },
		func() error { _, err := m.b.MobileLogin(m.ctx, mobileInput("", m.recovery[1])); return err },
	)
	exactlyOneAuthSuccess(t, results)
	for _, err := range results {
		if err != nil && !errors.Is(err, auth.ErrInvalidCredentials) {
			t.Fatalf("losing sign-in = %v, want invalid credentials", err)
		}
	}

	// Two servers receive the same grant with different valid factors.
	// Only the owner CAS winner may issue a device.
	input := mobileInput("", "")
	input.Model = "Phone"
	grant, _, err := m.a.StartMobileLogin(m.ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	var issued [2]auth.MobileLoginResult
	complete := func(i int, service *auth.Service) error {
		result, err := service.CompleteMobileLogin(m.ctx, grant, "", m.recovery[2+i])
		issued[i] = result
		return err
	}
	results = race(func() error { return complete(0, m.a) }, func() error { return complete(1, m.b) })
	winner := exactlyOneAuthSuccess(t, results)
	if !errors.Is(results[1-winner], auth.ErrLoginChallengeExpired) {
		t.Fatalf("losing exchange = %v", results[1-winner])
	}
	device, err := m.store.MobileDeviceByID(m.ctx, issued[winner].Device.ID)
	if err != nil || device.Model != input.Model {
		t.Fatalf("device metadata did not survive grant exchange: %v", err)
	}
}

// Whatever the order, a device that authenticates after "revoke all" was
// issued under the epoch that revocation set.
func TestMobileSignInRacingRevokeAll(t *testing.T) {
	m := newMobileIntegration(t)
	for i := 0; i < 3; i++ {
		var issued auth.MobileLoginResult
		results := race(
			func() error {
				var err error
				issued, err = m.a.MobileLogin(m.ctx, mobileInput("", m.recovery[2+i]))
				return err
			},
			func() error { return m.b.RevokeAllMobileDevices(m.ctx, auth.OwnerID) },
		)
		if results[0] != nil || results[1] != nil {
			t.Fatalf("round %d: sign-in=%v revoke=%v", i, results[0], results[1])
		}
		owner, err := m.store.OwnerByID(m.ctx, auth.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		_, authErr := m.a.AuthenticateMobile(m.ctx, issued.Token)
		valid := authErr == nil
		if valid != (issued.Device.DeviceEpoch == owner.MobileDeviceEpoch) {
			t.Fatalf("round %d: device epoch %q, owner epoch %q, authenticate=%v", i, issued.Device.DeviceEpoch, owner.MobileDeviceEpoch, authErr)
		}
		if authErr != nil && !errors.Is(authErr, auth.ErrInvalidSession) {
			t.Fatalf("round %d: %v", i, authErr)
		}
	}
}

func TestMobileDeviceStoreContract(t *testing.T) {
	m := newMobileIntegration(t)
	if _, err := m.store.OwnerByUsername(m.ctx, "nobody-here"); !errors.Is(err, auth.ErrNotFound) || !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("missing owner = %v, want ErrNotFound and ErrNoDocuments", err)
	}
	if _, err := m.store.OwnerByID(m.ctx, "nobody-here"); !errors.Is(err, auth.ErrNotFound) || !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("missing owner by id = %v", err)
	}
	if _, err := m.store.MobileDeviceByID(m.ctx, strings.Repeat("0", 32)); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("missing device = %v", err)
	}

	issued, err := m.a.MobileLogin(m.ctx, mobileInput("", m.recovery[5]))
	if err != nil {
		t.Fatal(err)
	}
	_, secret, _ := strings.Cut(strings.TrimPrefix(issued.Token, auth.MobileTokenPrefix), ".")
	var raw bson.M
	if err := m.store.database.Collection(MobileDevicesCollection).FindOne(m.ctx, bson.M{"_id": issued.Device.ID}).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if epoch, _ := raw["device_epoch"].(string); len(epoch) != 32 {
		t.Fatalf("stored epoch = %#v", raw["device_epoch"])
	}
	if dump := fmt.Sprint(raw); strings.Contains(dump, secret) || len(raw["token_hash"].(string)) != 64 {
		t.Fatalf("stored device = %v", raw)
	}
	stored, err := m.store.MobileDeviceByID(m.ctx, issued.Device.ID)
	if err != nil || stored.TokenHash != issued.Device.TokenHash || !stored.ExpiresAt.Equal(issued.Device.ExpiresAt.Truncate(time.Millisecond)) {
		t.Fatalf("read back = %+v, %v", stored, err)
	}

	// The validator refuses anything but a 64-hex hash in token_hash.
	bad := bson.M{"_id": strings.Repeat("a", 32), "owner_id": auth.OwnerID, "name": "x", "platform": "ios", "token_hash": issued.Token,
		"session_version": 1, "factor_generation": 1, "device_epoch": issued.Device.DeviceEpoch, "factor_kind": "totp", "created_at": time.Now(), "expires_at": time.Now().Add(time.Hour)}
	if _, err := m.store.database.Collection(MobileDevicesCollection).InsertOne(m.ctx, bad); err == nil {
		t.Fatal("validator accepted a bearer value as token_hash")
	}

	indexes := map[string]bson.M{}
	cursor, err := m.store.database.Collection(MobileDevicesCollection).Indexes().List(m.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var specs []bson.M
	if err := cursor.All(m.ctx, &specs); err != nil {
		t.Fatal(err)
	}
	for _, spec := range specs {
		indexes[spec["name"].(string)] = spec
	}
	if ttl, ok := indexes["expires_at_ttl"]; !ok || fmt.Sprint(ttl["expireAfterSeconds"]) != "0" {
		t.Fatalf("TTL index = %v", indexes)
	}
	if _, ok := indexes["owner_expires_at"]; !ok {
		t.Fatalf("owner index missing: %v", indexes)
	}

	// last_used_at moves only when absent or older than the bound.
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := m.store.TouchMobileDevice(m.ctx, issued.Device.ID, now, now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Minute)
	if err := m.store.TouchMobileDevice(m.ctx, issued.Device.ID, later, later.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if stored, _ := m.store.MobileDeviceByID(m.ctx, issued.Device.ID); stored.LastUsedAt == nil || !stored.LastUsedAt.Equal(now) {
		t.Fatalf("last_used_at = %v, want %v", stored.LastUsedAt, now)
	}

	other, err := m.a.MobileLogin(m.ctx, mobileInput("", m.recovery[6]))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.store.RevokeMobileDevice(m.ctx, "someone-else", issued.Device.ID, now, auth.MobileRevokedOwner); err != nil {
		t.Fatal(err)
	}
	if _, err := m.a.AuthenticateMobile(m.ctx, issued.Token); err != nil {
		t.Fatalf("another owner's revocation applied: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := m.a.RevokeMobileDevice(m.ctx, auth.OwnerID, issued.Device.ID); err != nil {
			t.Fatal(err)
		}
	}
	if stored, _ := m.store.MobileDeviceByID(m.ctx, issued.Device.ID); stored.RevokedAt == nil || stored.RevokedReason != auth.MobileRevokedOwner {
		t.Fatalf("revoked device = %+v", stored)
	}
	if err := m.store.TouchMobileDevice(m.ctx, issued.Device.ID, later.Add(time.Hour), later.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if stored, _ := m.store.MobileDeviceByID(m.ctx, issued.Device.ID); !stored.LastUsedAt.Equal(now) {
		t.Fatal("a revoked device recorded use")
	}
	_, err = m.a.AuthenticateMobile(m.ctx, issued.Token)
	var rejected *auth.MobileAuthError
	if !errors.As(err, &rejected) || rejected.Reason != auth.MobileRevoked {
		t.Fatalf("revoked token = %v", err)
	}
	devices, err := m.a.MobileDevices(m.ctx, auth.OwnerID)
	if err != nil || len(devices) != 1 || devices[0].ID != other.Device.ID {
		t.Fatalf("listed = %+v, %v", devices, err)
	}
	if err := m.a.RevokeAllMobileDevices(m.ctx, auth.OwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.a.AuthenticateMobile(m.ctx, other.Token); !errors.As(err, &rejected) || rejected.Reason != auth.MobileRevoked {
		t.Fatalf("token after revoke all = %v", err)
	}
	if devices, _ := m.a.MobileDevices(m.ctx, auth.OwnerID); len(devices) != 0 {
		t.Fatalf("listed after revoke all = %+v", devices)
	}
}

// The offline reset updates the owner with $inc instead of a CAS; it must
// move the revision so that a CAS prepared earlier cannot undo it.
func TestOfflinePasswordResetMovesTheOwnerRevision(t *testing.T) {
	m := newMobileIntegration(t)
	stale, err := m.store.OwnerByID(m.ctx, auth.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	offline, err := auth.NewService(offlineAuthStore{m.store})
	if err != nil {
		t.Fatal(err)
	}
	if err := offline.ResetPassword(m.ctx, "another correct horse battery"); err != nil {
		t.Fatal(err)
	}
	reset, err := m.store.OwnerByID(m.ctx, auth.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	if reset.Revision != stale.Revision+1 || reset.SessionVersion != stale.SessionVersion+1 {
		t.Fatalf("reset moved revision %d->%d, session version %d->%d", stale.Revision, reset.Revision, stale.SessionVersion, reset.SessionVersion)
	}
	if err := m.store.ReplaceOwnerCAS(m.ctx, stale.Revision, stale); !errors.Is(err, auth.ErrConflict) {
		t.Fatalf("stale CAS after the reset = %v, want ErrConflict", err)
	}
	if _, err := m.a.MobileLogin(m.ctx, mobileInput("", m.recovery[7])); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("old password after the reset = %v", err)
	}
}

// offlineAuthStore exposes only the plain repository, as the offline
// reset-password command's service sees it without the durable methods.
type offlineAuthStore struct{ auth.Repository }
