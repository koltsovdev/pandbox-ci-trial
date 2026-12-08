package conversation

// CreateParticipant is the ordered participant selection accepted by a
// conversation create front end.
type CreateParticipant struct {
	Role                 Role      `json:"role"`
	Agent                AgentSpec `json:"agent"`
	NativeConversationID string    `json:"native_conversation_id"`
}

// SetParticipants applies the common primary-first create contract.
func (r *CreateRequest) SetParticipants(participants []CreateParticipant) error {
	if len(participants) < 1 || len(participants) > 2 || participants[0].Role != Primary ||
		(len(participants) == 2 && participants[1].Role != Peer) {
		return ErrInvalidInput
	}
	r.Primary, r.PrimaryNative = participants[0].Agent, participants[0].NativeConversationID
	r.Peer, r.PeerNative = nil, ""
	if len(participants) == 2 {
		peer := participants[1]
		r.Peer, r.PeerNative = &peer.Agent, peer.NativeConversationID
	}
	return nil
}
