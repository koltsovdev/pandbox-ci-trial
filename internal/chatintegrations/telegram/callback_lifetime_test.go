package telegram

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestTelegramControlLifetimeAndBusyCallbackUseMattermostCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t)
		w, link := f.worker, f.links.link
		r := w.room(link.ChatID)
		target := linkedRoom{link, *f.links.generation.Load()}
		var outcome string
		f.tapReply = func(_ string, text string) { outcome = text }
		calls := 0
		w.showControl(t.Context(), r, &r.form, target, "Temporary form", choice{"Apply", func(_ context.Context, _ string) { calls++ }})
		action := callbackFor(t, r, "Apply")
		r.mu.Lock()
		w.handleCallback(action)
		r.mu.Unlock()
		if outcome != "Pandbox is processing an action in this channel. Please try again." || calls != 0 {
			t.Fatalf("wrong busy outcome: %q, calls=%d", outcome, calls)
		}
		t.Logf("Busy button: %s", outcome)
		time.Sleep(20 * time.Minute)
		w.handleCallback(action)
		if outcome != "This button has expired. Send the command again to reopen it." || calls != 0 {
			t.Fatalf("a 20-minute-old form was still actionable: %q, calls=%d", outcome, calls)
		}
		t.Logf("Expired button: %s", outcome)
		f.links.link = Link{}
		setupWizardFixture(t, w)
		wizardCommand(w, testGroup, 26, "/new")
		wizard := callbackFor(t, r, "Next")
		time.Sleep(21 * time.Minute)
		synctest.Wait()
		if r.menu == nil || !r.menu.expires.IsZero() {
			t.Fatal("the live wizard received a temporary-form expiry")
		}
		w.handleCallback(wizard)
		requireWizardText(t, r, "Choose a ready profile:")
	})
}
