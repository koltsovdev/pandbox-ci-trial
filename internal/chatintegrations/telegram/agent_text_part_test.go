package telegram

import (
	"fmt"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

func TestTelegramTextPartTransitions(t *testing.T) {
	type transition struct {
		state     textPartState
		outcome   delivery.Outcome
		permanent bool
	}
	unsent := transition{textPartUnsent, delivery.Refused, false}
	uncertain := transition{textPartUncertain, delivery.Unconfirmed, false}
	pendingWithAccessRefusal := transition{textPartUncertain, delivery.Refused, false}
	delivered := transition{textPartDelivered, delivery.Delivered, false}
	refused := transition{textPartRefused, delivery.Refused, true}
	observations := []struct {
		name          string
		result        delivery.Result
		settleRefusal bool
		want          [4]transition
	}{
		{"access refusal", delivery.Result{Outcome: delivery.Refused}, true, [4]transition{unsent, pendingWithAccessRefusal, delivered, refused}},
		{"superseded edit", delivery.Result{Outcome: delivery.Refused, Permanent: true}, false, [4]transition{unsent, uncertain, delivered, refused}},
		{"content refusal", delivery.Result{Outcome: delivery.Refused, Permanent: true}, true, [4]transition{refused, uncertain, delivered, refused}},
		{"unknown write", delivery.Result{Outcome: delivery.Unconfirmed}, true, [4]transition{uncertain, uncertain, delivered, refused}},
		{"acknowledged write", delivery.Result{Outcome: delivery.Delivered}, true, [4]transition{delivered, delivered, delivered, refused}},
	}
	for _, observation := range observations {
		for i, from := range []transition{unsent, uncertain, delivered, refused} {
			t.Run(fmt.Sprintf("%s/from-%d", observation.name, from.state), func(t *testing.T) {
				p := textPart{state: from.state, result: delivery.Result{Outcome: from.outcome, Permanent: from.permanent}}
				result := p.observe(observation.result, observation.settleRefusal)
				got := transition{p.state, result.Outcome, result.Permanent}
				if want := observation.want[i]; got != want {
					t.Fatalf("transition = %+v, want %+v", got, want)
				}
			})
		}
	}
}
