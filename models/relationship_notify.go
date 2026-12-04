package models

import (
	"github.com/kasuganosora/community/event"
	"gorm.io/gorm"
)

// RelationshipNotifier writes the follow or follow-request notification inside
// the caller's transaction. handled is true when a row was written or an
// existing follow notification already covers this pair, so the account event
// must not insert another one on a different connection.
type RelationshipNotifier func(tx *gorm.DB, follow *Follow, kind string) (handled bool, err error)

var relationshipNotifier RelationshipNotifier

// SetRelationshipNotifier registers the in-transaction notification writer.
// notifications installs it at init; tests that do not import that package
// keep the account event.
func SetRelationshipNotifier(fn RelationshipNotifier) {
	relationshipNotifier = fn
}

// RelationshipNotifierRegistered reports whether follow hooks write
// notifications themselves.
func RelationshipNotifierRegistered() bool {
	return relationshipNotifier != nil
}

// DeliverRelationshipNotification runs the registered writer. Callers that
// still insert a notification themselves should skip that insert when handled
// is true.
func DeliverRelationshipNotification(tx *gorm.DB, follow *Follow, kind string) (bool, error) {
	if relationshipNotifier == nil || follow == nil {
		return false, nil
	}
	return relationshipNotifier(tx, follow, kind)
}

func triggerRelationshipNotification(tx *gorm.DB, follow *Follow, kind string) error {
	handled, err := DeliverRelationshipNotification(tx, follow, kind)
	if err != nil || handled {
		return err
	}
	event.Trigger("account", event.Event{Name: kind, Data: follow})
	return nil
}
