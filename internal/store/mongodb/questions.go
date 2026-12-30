package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// questionNumbersField is the installation field of the last question number
// each owner used.
const questionNumbersField = "question_numbers"

// NextQuestionNumber counts the owner's questions. A number whose question
// was not saved is not used again.
func (s *Store) NextQuestionNumber(ctx context.Context, owner string) (int64, error) {
	if err := s.checkMutation(); err != nil {
		return 0, err
	}
	key := pairSettingsKey(owner)
	path := questionNumbersField + "." + key
	var installation struct {
		Numbers map[string]int64 `bson:"question_numbers"`
	}
	err := s.database.Collection(InstallationsCollection).FindOneAndUpdate(ctx, bson.M{"_id": "installation"}, bson.M{"$inc": bson.M{path: int64(1)}},
		options.FindOneAndUpdate().SetReturnDocument(options.After).SetProjection(bson.M{path: 1, "_id": 0})).Decode(&installation)
	if err != nil {
		return 0, err
	}
	number := installation.Numbers[key]
	if number <= 0 {
		return 0, errors.New("the question number was not counted")
	}
	return number, nil
}

// QuestionRooms reads the owner's conversations with cards, the badge
// and repository of their sandboxes and the outcomes of the answers.
func (s *Store) QuestionRooms(ctx context.Context, owner string) ([]conversation.QuestionRoom, error) {
	var rooms []conversation.Conversation
	err := s.findAll(ctx, ConversationsCollection, bson.M{"owner_id": owner, "$or": bson.A{
		bson.M{"questions.0": bson.M{"$exists": true}}, bson.M{"merge_requests.0": bson.M{"$exists": true}}}}, bson.M{
		"session_id": 1, "status": 1, "questions": 1, "merge_requests": 1, "inbox.id": 1, "inbox.state": 1, "finished.message_id": 1, "finished.state": 1,
	}, &rooms)
	if err != nil || len(rooms) == 0 {
		return nil, err
	}
	var sessionIDs, outcomeIDs []string
	for _, room := range rooms {
		sessionIDs = append(sessionIDs, room.SessionID)
		for _, question := range room.Questions {
			if question.MessageID != "" {
				outcomeIDs = append(outcomeIDs, room.ID+"/"+question.MessageID)
			}
		}
	}
	var sandboxes []session.Record
	if err := s.findAll(ctx, SessionsCollection, bson.M{"_id": bson.M{"$in": sessionIDs}, "owner_id": owner},
		bson.M{"display_identity": 1, "repository_path": 1}, &sandboxes); err != nil {
		return nil, err
	}
	places := make(map[string]session.Record, len(sandboxes))
	for _, sandbox := range sandboxes {
		places[sandbox.ID] = sandbox
	}
	var outcomes []outcomeDocument
	if len(outcomeIDs) != 0 {
		if err := s.findAll(ctx, ConversationMessagesCollection, bson.M{"_id": bson.M{"$in": outcomeIDs}, "kind": messageOutcomeKind},
			bson.M{"conversation_id": 1, "message_id": 1, "state": 1}, &outcomes); err != nil {
			return nil, err
		}
	}
	states := make(map[string]map[string]string)
	for _, outcome := range outcomes {
		room := outcome.Message.ConversationID
		if states[room] == nil {
			states[room] = make(map[string]string)
		}
		states[room][outcome.Message.ID] = outcome.Message.State
	}
	result := make([]conversation.QuestionRoom, 0, len(rooms))
	for _, room := range rooms {
		place := places[room.SessionID]
		if place.DisplayIdentity != nil {
			if identity, known := session.ResolveDisplayIdentity(*place.DisplayIdentity); known {
				place.DisplayIdentity = &identity
			}
		}
		result = append(result, conversation.QuestionRoom{Conversation: room, Sandbox: place.DisplayIdentity,
			Repository: session.SafeRepositoryPath(place.RepositoryPath), Outcomes: states[room.ID]})
	}
	return result, nil
}

func (s *Store) findAll(ctx context.Context, collection string, filter, projection bson.M, result any) error {
	cursor, err := s.database.Collection(collection).Find(ctx, filter, options.Find().SetProjection(projection))
	if err != nil {
		return err
	}
	defer cursor.Close(ctx)
	return cursor.All(ctx, result)
}
