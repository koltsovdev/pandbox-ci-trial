package chatintegrations

import (
	"crypto/sha256"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func checkBindingNow(codes *Codes, instance Instance, userID, value, messageID string, direct bool) (Binding, bool) {
	binding, result := codes.Check(instance, value, BindingMessage{ID: messageID, UserID: userID, SentAt: time.Now(), Direct: direct})
	return binding, result == BindingAccepted
}

func TestCodeIsScopedExpiringAndSingleUse(t *testing.T) {
	var codes Codes
	instance := Instance{Provider: "mattermost", ID: "this-server-and-bot"}
	other := Instance{Provider: "mattermost", ID: "another-server-or-bot"}
	code, err := codes.Issue(instance)
	if err != nil || !code.ExpiresAt.After(time.Now()) {
		t.Fatalf("issue code: %v", err)
	}
	if _, ok := checkBindingNow(&codes, other, "sender", code.Value, "some-id", true); ok {
		t.Fatal("a different instance redeemed the code")
	}
	if _, ok := checkBindingNow(&codes, instance, "sender", "wrong-code", "some-id", true); ok {
		t.Fatal("wrong code was accepted")
	}
	var won atomic.Int32
	var callers sync.WaitGroup
	for range 8 {
		callers.Go(func() {
			if binding, ok := checkBindingNow(&codes, instance, "sender", code.Value, "some-id", true); ok {
				if !binding.Matches(instance, "sender") || binding.Matches(instance, "another") || binding.Matches(other, "sender") {
					t.Error("binding matched the wrong sender or instance")
				}
				won.Add(1)
			}
		})
	}
	callers.Wait()
	if count := won.Load(); count != 1 {
		t.Fatalf("redemptions = %d, want 1", count)
	}
	next, err := codes.Issue(instance)
	if err != nil {
		t.Fatal(err)
	}
	entry := codes.pending[instance.Provider]
	entry.expires = time.Now().Add(-time.Second)
	codes.pending[instance.Provider] = entry
	if _, ok := checkBindingNow(&codes, instance, "sender", next.Value, "some-id", true); ok {
		t.Fatal("expired code was accepted")
	}
}

func TestCodeAttemptsAreSharedAcrossSendersAndReissues(t *testing.T) {
	var codes Codes
	bot := Instance{Provider: "telegram", ID: "bot"}
	other := Instance{Provider: "telegram", ID: "other"}
	first, err := codes.Issue(bot)
	if err != nil {
		t.Fatal(err)
	}
	wrong := func(c Code) string {
		if c.Value == "000000" {
			return "999999"
		}
		return "000000"
	}
	checkBindingNow(&codes, bot, "sender-a", wrong(first), "first-dm", true)
	checkBindingNow(&codes, bot, "sender-b", wrong(first), "second-dm", true)
	next, err := codes.Issue(bot)
	if err != nil || next.Value == first.Value || codes.Matches(bot, first.Value) {
		t.Fatal("reissue did not replace the challenge")
	}
	for range 6 {
		checkBindingNow(&codes, bot, "sender-a", wrong(next), "first-dm", true)
		checkBindingNow(&codes, bot, "sender-b", wrong(next), "group-post", false)
	}
	checkBindingNow(&codes, bot, "sender-c", wrong(next), "third-dm", true)
	checkBindingNow(&codes, bot, "sender-d", wrong(next), "fourth-dm", true)
	if codes.PendingUntil(bot) == nil {
		t.Fatal("duplicate deliveries or group posts spent an attempt")
	}
	checkBindingNow(&codes, bot, "sender-e", wrong(next), "fifth-dm", true)
	if codes.PendingUntil(bot) != nil {
		t.Fatal("the fifth distinct wrong DM did not invalidate the challenge")
	}
	if _, err := codes.Issue(bot); !errors.Is(err, ErrBindingAttemptsExhausted) {
		t.Fatalf("reissue bypassed the cooldown: %v", err)
	}
	if _, err := codes.Issue(other); err != nil {
		t.Fatal("another bot inherited the cooldown", err)
	}
	budget := codes.attempts[bot]
	budget.resetAt = time.Now().Add(-time.Second)
	codes.attempts[bot] = budget
	if _, err := codes.Issue(bot); err != nil {
		t.Fatal("issue after the cooldown", err)
	}
}

func TestCodeFormatsPreserveLeadingZerosAndConsumeAGroupLeak(t *testing.T) {
	bot := Instance{Provider: "mattermost", ID: "bot"}
	for _, value := range []string{"012345", "012 345", "012-345", " \t012 345\n"} {
		codes := Codes{pending: map[string]challenge{bot.Provider: {
			instance: bot, digest: sha256.Sum256([]byte("012345")), expires: time.Now().Add(time.Minute),
		}}}
		if !IsBindingCode(value) || !codes.Matches(bot, value) {
			t.Fatal("valid six-digit format was rejected")
		}
		if _, ok := checkBindingNow(&codes, bot, "sender", value, "group", false); ok || codes.PendingUntil(bot) != nil {
			t.Fatal("code exposed outside the DM was retained or linked an owner")
		}
	}
	for _, value := range []string{"12345", "0123456", "012  345", "012–345", "０１２３４５", "012345\u200e"} {
		if IsBindingCode(value) {
			t.Fatal("unexpected code format allowed")
		}
	}
}

func TestLateReissueDoesNotResetTheBudgetDuringTheReplacementCode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var codes Codes
		bot := Instance{Provider: "telegram", ID: "bot"}
		wrong := func(code Code) string {
			if code.Value == "000000" {
				return "999999"
			}
			return "000000"
		}
		first, err := codes.Issue(bot)
		if err != nil {
			t.Fatal(err)
		}
		checkBindingNow(&codes, bot, "one", wrong(first), "first-dm", true)
		checkBindingNow(&codes, bot, "two", wrong(first), "second-dm", true)
		time.Sleep(4 * time.Minute)
		next, err := codes.Issue(bot)
		if err != nil {
			t.Fatal(err)
		}
		checkBindingNow(&codes, bot, "three", wrong(next), "third-dm", true)
		time.Sleep(90 * time.Second)
		checkBindingNow(&codes, bot, "four", wrong(next), "fourth-dm", true)
		checkBindingNow(&codes, bot, "five", wrong(next), "fifth-dm", true)
		if codes.PendingUntil(bot) != nil {
			t.Fatal("the original cooldown elapsed and effectively reset the active code's budget")
		}
		time.Sleep(attemptCooldown - time.Second)
		if _, err := codes.Issue(bot); !errors.Is(err, ErrBindingAttemptsExhausted) {
			t.Fatal("the exhausted budget did not enforce a full cooldown")
		}
		time.Sleep(time.Second)
		if _, err := codes.Issue(bot); err != nil {
			t.Fatal(err)
		}
	})
}
