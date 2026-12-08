package conversation

import (
	"encoding/json"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Reserve the event envelope below the Legacy client's 4 MiB SSE frame
// limit. The JSON measurement includes escaping and every step's labels.
const planPayloadLimit = (4 << 20) - (4 << 10)

const (
	PlanPending    = "pending"
	PlanInProgress = "in_progress"
	PlanCompleted  = "completed"
)

// PlanItem is one step of a complete native plan snapshot, in provider order.
type PlanItem struct {
	Text   string `bson:"text" json:"text"`
	Status string `bson:"status" json:"status"`
}

func parseCodexPlan(raw json.RawMessage) []observation {
	var params struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Plan     []struct {
			Step   string `json:"step"`
			Status string `json:"status"`
		} `json:"plan"`
	}
	if json.Unmarshal(raw, &params) != nil || strings.TrimSpace(params.ThreadID) == "" ||
		strings.TrimSpace(params.TurnID) == "" || params.Plan == nil {
		return nil
	}
	items := make([]PlanItem, len(params.Plan))
	for i, step := range params.Plan {
		status := step.Status
		switch status {
		case "inProgress":
			status = PlanInProgress
		case PlanPending, PlanCompleted:
		default:
			return nil
		}
		if strings.TrimSpace(step.Step) == "" {
			return nil
		}
		items[i] = PlanItem{Text: step.Step, Status: status}
	}
	return []observation{{kind: obsPlan, source: params.ThreadID, turnID: params.TurnID, plan: items}}
}

func (r *runner) observePlan(role Role, a *Participant, o observation) {
	if !a.ConversationStarted || o.source != a.ConversationID || a.State != AgentWorking ||
		a.TurnID != o.turnID || a.PendingTurn != "" {
		return
	}
	r.emit(EventAgentTodo, role, map[string]any{"items": o.plan})
}

// PlanItems returns the complete snapshot and distinguishes a clear from
// invalid or missing data. MongoDB reads the Data array as nested BSON.
func (e Event) PlanItems() ([]PlanItem, bool) {
	raw := e.Data["items"]
	items, ok := raw.([]PlanItem)
	if !ok {
		kind, value, err := bson.MarshalValue(raw)
		if err != nil || kind != bson.TypeArray || bson.UnmarshalValue(kind, value, &items) != nil {
			return nil, false
		}
	}
	if items == nil {
		return nil, false
	}
	for _, item := range items {
		switch item.Status {
		case PlanPending, PlanInProgress, PlanCompleted:
		default:
			return nil, false
		}
		if strings.TrimSpace(item.Text) == "" {
			return nil, false
		}
	}
	return items, true
}
