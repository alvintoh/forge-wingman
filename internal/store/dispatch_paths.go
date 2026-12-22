package store

import (
	"context"
	"strings"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The collections the records that once shared the dispatch collection now
// live in; the singletons live in settingsCollection under their old ids.
const (
	noticesCollection         = "notices"
	rejectedTicketsCollection = "rejected_tickets"
	rulesetMarksCollection    = "ruleset_marks"
	sessionBindingsCollection = "session_bindings"
	unfoundPRsCollection      = "unfound_prs"
	webhookSessionsCollection = "webhook_sessions"
)

// dispatchCollection held every record above, one id prefix per kind, and
// every singleton; it is read as a fallback and never written.
const dispatchCollection = "dispatch"

// The id prefixes the kinds carried in the dispatch collection.
const (
	noticePrefix         = "notice-"
	rejectedPrefix       = "rejected-"
	rulesetMarkPrefix    = "ruleset-required-"
	sessionBindingPrefix = "session-"
	unfoundPrefix        = "unfound-"
	webhookPrefix        = "webhook-"
)

// Everything below the constants exists only while a webhook or a document
// written under the dispatch collection can still be read: reads fall back to
// the old path, deletes reach both, and writes never touch it.

// legacyDoc is the document a record had in the dispatch collection, whose ids
// carried prefix; a singleton has none.
func legacyDoc(client *firestore.Client, prefix, id string) *firestore.DocumentRef {
	return client.Collection(dispatchCollection).Doc(prefix + id)
}

// getOrLegacy reads cur, and legacy when cur does not exist.
func getOrLegacy(ctx context.Context, cur, legacy *firestore.DocumentRef) (*firestore.DocumentSnapshot, error) {
	snap, err := cur.Get(ctx)
	if status.Code(err) == codes.NotFound {
		return legacy.Get(ctx)
	}
	return snap, err
}

// txGetOrLegacy is getOrLegacy inside tx.
func txGetOrLegacy(tx *firestore.Transaction, cur, legacy *firestore.DocumentRef) (*firestore.DocumentSnapshot, error) {
	snap, err := tx.Get(cur)
	if status.Code(err) == codes.NotFound {
		return tx.Get(legacy)
	}
	return snap, err
}

// txExistsEither reads both paths of a record inside tx and reports whether
// either holds a document.
func txExistsEither(tx *firestore.Transaction, cur, legacy *firestore.DocumentRef) (bool, error) {
	_, err := txGetOrLegacy(tx, cur, legacy)
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	return err == nil, err
}

// adoptLegacy copies legacy to cur unless cur exists, so a merge write to cur
// does not start from an empty document and drop what the old one held.
func adoptLegacy(ctx context.Context, cur, legacy *firestore.DocumentRef) error {
	if _, err := cur.Get(ctx); status.Code(err) != codes.NotFound {
		return err
	}
	snap, err := legacy.Get(ctx)
	if status.Code(err) == codes.NotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := cur.Create(ctx, snap.Data()); err != nil && status.Code(err) != codes.AlreadyExists {
		return err
	}
	return nil
}

// reshapedPath is where an old dispatch document lives now.
type reshapedPath struct {
	Kind       string
	Collection string
	ID         string
}

// reshapedPrefixes maps the id prefixes of the dispatch collection to the
// kind and collection their records moved to.
var reshapedPrefixes = []struct{ prefix, kind, collection string }{
	{noticePrefix, "notice", noticesCollection},
	{webhookPrefix, "webhook", webhookSessionsCollection},
	{sessionBindingPrefix, "session", sessionBindingsCollection},
	{rejectedPrefix, "rejected", rejectedTicketsCollection},
	{unfoundPrefix, "unfound", unfoundPRsCollection},
	{rulesetMarkPrefix, "ruleset", rulesetMarksCollection},
}

// reshapedSingletons are the dispatch document ids that moved unchanged to the
// settings collection.
var reshapedSingletons = []string{
	ledgerDocID, breakerDocID, pollClockDocID, peakModeDocID, autoMergeSwitchDocID, openRewritesDocID, phaseWakeDocID,
}

// reshapeDispatchID maps the id of a dispatch document to its new path, and
// reports false for an id no kind owns.
func reshapeDispatchID(id string) (reshapedPath, bool) {
	for _, p := range reshapedPrefixes {
		if rest, ok := strings.CutPrefix(id, p.prefix); ok && rest != "" {
			return reshapedPath{Kind: p.kind, Collection: p.collection, ID: rest}, true
		}
	}
	for _, s := range reshapedSingletons {
		if id == s {
			return reshapedPath{Kind: s, Collection: settingsCollection, ID: s}, true
		}
	}
	return reshapedPath{}, false
}
