package installation

import (
	"errors"

	"github.com/koltsovdev/pandbox/internal/terminaltitle"
)

var (
	ErrInvalidSessionGroups  = errors.New("invalid session groups")
	ErrSessionGroupsConflict = errors.New("session groups revision conflict")
)

type SessionGroup struct {
	ID         string   `json:"id" bson:"id"`
	Name       string   `json:"name" bson:"name"`
	SessionIDs []string `json:"session_ids" bson:"session_ids"`
}

type SessionGroupSettings struct {
	Revision int64          `json:"revision" bson:"revision"`
	Groups   []SessionGroup `json:"groups" bson:"groups"`
}

// NormalizeSessionGroups trims names and checks the entire list before
// membership is filtered, including IDs that may have just been deleted.
func NormalizeSessionGroups(groups []SessionGroup) error {
	if groups == nil || len(groups) > 50 {
		return ErrInvalidSessionGroups
	}
	seen := make(map[string]bool, len(groups))
	sessions := make(map[string]bool)
	for i, group := range groups {
		name, ok := terminaltitle.Normalize(group.Name)
		if !ok || !validSessionGroupID(group.ID) || seen[group.ID] || group.SessionIDs == nil || len(sessions)+len(group.SessionIDs) > 1000 {
			return ErrInvalidSessionGroups
		}
		groups[i].Name = name
		seen[group.ID] = true
		for _, id := range group.SessionIDs {
			if id == "" || sessions[id] {
				return ErrInvalidSessionGroups
			}
			sessions[id] = true
		}
	}
	return nil
}
