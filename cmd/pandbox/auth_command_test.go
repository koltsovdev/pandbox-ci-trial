package main

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

func TestResetPasswordRejectsMismatchBeforeConnecting(t *testing.T) {
	values := [][]byte{[]byte("first correct password"), []byte("different correct password")}
	var output bytes.Buffer
	err := resetPassword(context.Background(), func(string) string { return "" }, &output, func() ([]byte, error) {
		value := values[0]
		values = values[1:]
		return value, nil
	})
	if err == nil || !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("resetPassword() error = %v, want mismatch", err)
	}
	if output.String() != "New password: \nConfirm new password: \n" {
		t.Fatalf("prompt output = %q", output.String())
	}
}

func TestRunCommandRequiresInteractiveTerminal(t *testing.T) {
	readEnd, writeEnd, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer readEnd.Close()
	defer writeEnd.Close()
	handled, err := runCommand(context.Background(), []string{"auth", "reset-password"}, func(string) string { return "" }, readEnd, &bytes.Buffer{}, &bytes.Buffer{})
	if !handled || err == nil || !strings.Contains(err.Error(), "interactive terminal") {
		t.Fatalf("runCommand() = %t, %v", handled, err)
	}
}

func TestBootstrapCLIRequiresExplicitUsernameAndSafeOutputMode(t *testing.T) {
	for _, args := range [][]string{{"auth", "bootstrap"}, {"auth", "bootstrap", "--username", "owner", "--output", "yaml"}} {
		handled, err := runCommand(context.Background(), args, func(string) string { return "" }, nil, &bytes.Buffer{}, &bytes.Buffer{})
		if !handled || err == nil {
			t.Fatalf("runCommand(%v) = %t, %v, want handled validation error", args, handled, err)
		}
	}
}

func TestVersionJSONDoesNotNeedRuntimeDependencies(t *testing.T) {
	var output bytes.Buffer
	handled, err := runCommand(context.Background(), []string{"version", "--output", "json"}, func(string) string { return "" }, nil, &output, &bytes.Buffer{})
	if err != nil || !handled || !strings.Contains(output.String(), `"revision"`) || !strings.Contains(output.String(), `"platform"`) {
		t.Fatalf("version command handled=%t output=%q err=%v", handled, output.String(), err)
	}
}

func TestUpdateSmokeRequiresTheRoomCheckingUpdater(t *testing.T) {
	handled, err := runCommand(t.Context(), []string{"environment-probe", "smoke"}, func(string) string { return "" }, nil, &bytes.Buffer{}, &bytes.Buffer{})
	if !handled || err == nil || !strings.Contains(err.Error(), "open rooms") {
		t.Fatalf("runCommand() = %t, %v", handled, err)
	}
}

func TestUpdateSmokeRejectsCgroupfsOnlyUpdater(t *testing.T) {
	env := func(name string) string {
		if name == "PANDBOX_UPDATE_ROOM_CHECK" {
			return "1"
		}
		return ""
	}
	handled, err := runCommand(t.Context(), []string{"environment-probe", "smoke"}, env, nil, &bytes.Buffer{}, &bytes.Buffer{})
	if !handled || err == nil || !strings.Contains(err.Error(), "systemd sandbox slice") {
		t.Fatalf("runCommand() = %t, %v", handled, err)
	}
}
