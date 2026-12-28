package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

const (
	autoMergeSwitchDocID = "auto-merge"
	enabledField         = "enabled"
	escapedPRField       = "escaped_pr"
	escapedRepoField     = "escaped_repo"
	escapedByField       = "escaped_by"
	escapedReasonField   = "escaped_reason"
	escapedAtField       = "escaped_at"
	clearedEscapesField  = "cleared_escapes"
	repositoriesField    = "repositories"
	frontEndChoicesField = "front_end"
	frontEndSeededField  = "front_end_seeded"
)

// AutoMergeSetting is the owner's auto-merge document: the switch, each
// repository's auto-merge and front-end choices, and the auto-merged PR a later
// merge reverted or fixed, which holds auto-merge off until the owner switches
// it on again.
type AutoMergeSetting struct {
	// Enabled is the owner's switch, on while no document is stored.
	Enabled bool
	// Escaped is the escape latch, its PR zero when none holds.
	Escaped dispatcher.MergeEscape
	// Repositories maps each repository with a saved choice, as a lower-case
	// owner/name, to whether auto-merge is on for it.
	Repositories map[string]bool
	// FrontEnd maps each repository with a saved choice, as a lower-case
	// owner/name, to whether front-end changes merge themselves for it.
	FrontEnd map[string]bool
	// FrontEndSeeded reports whether the listed projects' front-end defaults
	// have been stored; a missing choice waits once it is set.
	FrontEndSeeded bool
}

// RepositoryOn reports whether repository's saved choice is on, matched without
// letter case. It is false for one never saved and for a name that is not
// owner/name.
func (s AutoMergeSetting) RepositoryOn(repository string) bool {
	return ValidRepository(repository) && s.Repositories[strings.ToLower(repository)]
}

// FrontEndOn reports whether repository's saved front-end choice is on, matched
// without letter case. It is false for one never saved and for a name that is
// not owner/name.
func (s AutoMergeSetting) FrontEndOn(repository string) bool {
	return ValidRepository(repository) && s.FrontEnd[strings.ToLower(repository)]
}

// FrontEndChoiceOn reports a listed repository's front-end choice, using the
// unseeded default when none is saved: off for one named in frontEndPaths and
// on for another already listed project. Once seeded, a choice never saved is
// off, as a newly listed project starts. Unknown or unreadable paths fail closed.
func (s AutoMergeSetting) FrontEndChoiceOn(repository, frontEndPaths string, pathsKnown ...bool) bool {
	if !ValidRepository(repository) {
		return false
	}
	key := strings.ToLower(repository)
	if on, saved := s.FrontEnd[key]; saved {
		return on
	}
	if s.FrontEndSeeded {
		return false
	}
	known := true
	if len(pathsKnown) > 0 {
		known = pathsKnown[0]
	}
	if !known {
		return false
	}
	named, ok := frontEndRepositoriesOf(frontEndPaths)
	return ok && !named[key]
}

// Allows reports whether the settings let a pull request of repository merge by
// itself: the switch and the repository's choice are on, and no escape is latched.
func (s AutoMergeSetting) Allows(repository string) bool {
	return s.Enabled && s.RepositoryOn(repository) && s.Escaped.PR == 0
}

// AutoMergeAllowed reads the settings once and returns their Allows.
func (a *AutoMergeSwitches) AutoMergeAllowed(ctx context.Context) (func(repository string) bool, error) {
	setting, err := a.Read(ctx)
	if err != nil {
		return nil, err
	}
	return setting.Allows, nil
}

// AnyRepositoryOn reports whether any repository's saved choice is on.
func (s AutoMergeSetting) AnyRepositoryOn() bool {
	for _, on := range s.Repositories {
		if on {
			return true
		}
	}
	return false
}

// ErrAutoMergeMalformed is a stored auto-merge document that cannot be trusted. Its
// text can name a repository, so a public log leaves it out.
var ErrAutoMergeMalformed = errors.New("the stored document is malformed")

// AutoMergeSwitches keeps the settings/auto-merge document the owner sets and every pr-meta and the surface read.
type AutoMergeSwitches struct {
	client *firestore.Client
}

// NewAutoMergeSwitches returns an AutoMergeSwitches backed by client.
func NewAutoMergeSwitches(client *firestore.Client) *AutoMergeSwitches {
	return &AutoMergeSwitches{client: client}
}

func (a *AutoMergeSwitches) doc() *firestore.DocumentRef {
	return a.client.Collection(settingsCollection).Doc(autoMergeSwitchDocID)
}

// Read returns the owner's switch, the escape latch and every repository's
// auto-merge and front-end choices in one read. While no document is stored the
// switch is on, nothing is latched and no repository's choice is on. A field it
// does not name is left unread. A switch or a choice that is not a boolean, a
// document without the switch, and two choices for one repository are errors
// rather than guesses.
func (a *AutoMergeSwitches) Read(ctx context.Context) (AutoMergeSetting, error) {
	out := AutoMergeSetting{Enabled: true}
	snap, err := a.doc().Get(ctx)
	if status.Code(err) == codes.NotFound {
		return out, nil
	}
	if err != nil {
		return AutoMergeSetting{}, fmt.Errorf("reading the auto-merge settings: %w", err)
	}
	setting, err := decodeAutoMergeSetting(snap.Data())
	if err != nil {
		return AutoMergeSetting{}, fmt.Errorf("reading the auto-merge settings: %w: %w", ErrAutoMergeMalformed, err)
	}
	return setting, nil
}

// decodeAutoMergeSetting reads a stored auto-merge document, or says why it cannot be trusted.
func decodeAutoMergeSetting(row map[string]any) (AutoMergeSetting, error) {
	out := AutoMergeSetting{Enabled: true}
	// A stored document always carries the switch: the writers materialise it
	// when they create the document. One without it is a switch key lost or
	// renamed, which reads as an error rather than as on.
	if raw, stored := row[enabledField]; stored {
		enabled, ok := raw.(bool)
		if !ok {
			return AutoMergeSetting{}, fmt.Errorf("%q is not a boolean", enabledField)
		}
		out.Enabled = enabled
	} else if len(row) > 0 {
		return AutoMergeSetting{}, fmt.Errorf("%q is missing from a stored document", enabledField)
	}
	out.Escaped = escapedOf(row)
	repositories, err := choicesOf(row, repositoriesField)
	if err != nil {
		return AutoMergeSetting{}, err
	}
	out.Repositories = repositories
	frontEnd, err := choicesOf(row, frontEndChoicesField)
	if err != nil {
		return AutoMergeSetting{}, err
	}
	out.FrontEnd = frontEnd
	if raw, stored := row[frontEndSeededField]; stored {
		seeded, ok := raw.(bool)
		if !ok {
			return AutoMergeSetting{}, fmt.Errorf("%q is not a boolean", frontEndSeededField)
		}
		out.FrontEndSeeded = seeded
	}
	return out, nil
}

// choicesOf reads the saved choices in field, none when the field is absent.
// Two spellings of one repository are an error, since either could be the
// owner's.
func choicesOf(row map[string]any, field string) (map[string]bool, error) {
	raw, stored := row[field]
	if !stored {
		return nil, nil
	}
	fields, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%q is not a map", field)
	}
	out := make(map[string]bool, len(fields))
	for name, choice := range fields {
		on, ok := choice.(bool)
		if !ok {
			return nil, fmt.Errorf("the choice for %q is not a boolean", name)
		}
		key := strings.ToLower(name)
		if _, twice := out[key]; twice {
			return nil, fmt.Errorf("%q has two choices", key)
		}
		out[key] = on
	}
	return out, nil
}

// escapedOf reads the escape latch a stored document carries, its PR zero when
// none holds.
func escapedOf(row map[string]any) dispatcher.MergeEscape {
	pr, _ := row[escapedPRField].(int64)
	by, _ := row[escapedByField].(int64)
	e := dispatcher.MergeEscape{
		Repo:   str(row, escapedRepoField),
		PR:     int(pr),
		By:     int(by),
		Reason: str(row, escapedReasonField),
	}
	e.At, _ = row[escapedAtField].(time.Time)
	return e
}

// escapeSnapshot reads the stored document inside tx: its fields, and whether a
// document exists at all.
func (a *AutoMergeSwitches) escapeSnapshot(tx *firestore.Transaction) (map[string]any, bool, error) {
	snap, err := tx.Get(a.doc())
	if status.Code(err) == codes.NotFound {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return snap.Data(), true, nil
}

// clearedOf reads the escaped PRs the owner has acknowledged, as EscapeKey names them.
func clearedOf(row map[string]any) []string {
	list, _ := row[clearedEscapesField].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		if key, ok := v.(string); ok {
			out = append(out, key)
		}
	}
	return out
}

// State reads what the document holds about escapes: whether one is latched and
// which escaped PRs the owner has acknowledged.
func (a *AutoMergeSwitches) State(ctx context.Context) (dispatcher.EscapeState, error) {
	snap, err := a.doc().Get(ctx)
	if status.Code(err) == codes.NotFound {
		return dispatcher.EscapeState{}, nil
	}
	if err != nil {
		return dispatcher.EscapeState{}, fmt.Errorf("reading the escaped pull requests: %w", err)
	}
	row := snap.Data()
	return dispatcher.EscapeState{Latched: escapedOf(row).PR > 0, Cleared: clearedOf(row)}, nil
}

// SetEnabled stores the switch, effective from the next pr-meta. Switching on
// clears the escape latch and remembers the PR it named as acknowledged: the
// owner switching it on again is what accepts that escape, and the same revert or
// fix is read again on every poll, so without the memory it would latch again.
func (a *AutoMergeSwitches) SetEnabled(ctx context.Context, enabled bool, at time.Time) error {
	err := a.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		write := map[string]any{enabledField: enabled, setAtField: at}
		if enabled {
			row, _, err := a.escapeSnapshot(tx)
			if err != nil {
				return err
			}
			if latched := escapedOf(row); latched.PR > 0 {
				write[clearedEscapesField] = firestore.ArrayUnion(dispatcher.EscapeKey(latched.Repo, latched.PR))
			}
			for _, field := range []string{escapedPRField, escapedRepoField, escapedByField, escapedReasonField, escapedAtField} {
				write[field] = firestore.Delete
			}
		}
		return tx.Set(a.doc(), write, firestore.MergeAll)
	})
	if err != nil {
		return fmt.Errorf("setting the auto-merge switch: %w", err)
	}
	return nil
}

// SetRepositoryEnabled stores repository's choice, effective from the next
// pr-meta, and writes nothing else of a stored document. When none is stored, or
// it is empty, the switch is written on, since a document without the switch reads
// as an error.
func (a *AutoMergeSwitches) SetRepositoryEnabled(ctx context.Context, repository string, enabled bool) error {
	if !ValidRepository(repository) {
		return fmt.Errorf("setting a repository's auto-merge choice: %q is not owner/name", repository)
	}
	err := a.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		return a.writeRepositoryChoice(tx, repository, enabled, repositoriesField, a.escapeSnapshot)
	})
	if err != nil {
		return fmt.Errorf("setting a repository's auto-merge choice: %w", err)
	}
	return nil
}

// snapshot reads a transaction's stored document.
type snapshot func(*firestore.Transaction) (map[string]any, bool, error)

// writeRepositoryChoice saves repository's choice in field over the snapshot's row.
func (a *AutoMergeSwitches) writeRepositoryChoice(tx *firestore.Transaction, repository string, enabled bool, field string, read snapshot) error {
	row, _, err := read(tx)
	if err != nil {
		return err
	}
	return tx.Set(a.doc(), repositoryChoiceWrite(row, repository, enabled, field), firestore.MergeAll)
}

// SetRepositoryFrontEndEnabled stores whether repository's front-end changes
// merge themselves, effective from the next pr-meta, and writes nothing else of
// a stored document. When none is stored, or it is empty, the switch is written
// on, since a document without the switch reads as an error.
func (a *AutoMergeSwitches) SetRepositoryFrontEndEnabled(ctx context.Context, repository string, enabled bool) error {
	if !ValidRepository(repository) {
		return fmt.Errorf("setting a repository's front-end choice: %q is not owner/name", repository)
	}
	err := a.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		return a.writeRepositoryChoice(tx, repository, enabled, frontEndChoicesField, a.escapeSnapshot)
	})
	if err != nil {
		return fmt.Errorf("setting a repository's front-end choice: %w", err)
	}
	return nil
}

// SeedFrontEndChoices stores a default front-end choice for every listed
// repository the first time the document is read by a build carrying valid
// frontEndPaths. A repository named in frontEndPaths starts off, and one
// already listed and not named there starts on; later repositories have no
// stored choice and wait. A saved choice is kept, and unreadable paths store
// nothing so a later fix can seed.
func (a *AutoMergeSwitches) SeedFrontEndChoices(ctx context.Context, repositories []string, frontEndPaths string) error {
	named, pathsRead := frontEndRepositoriesOf(frontEndPaths)
	if !pathsRead {
		return errors.New("seeding the front-end choices: WINGMAN_FRONT_END_PATHS is not valid JSON")
	}
	err := a.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		return a.seedFrontEndChoices(tx, repositories, named, a.escapeSnapshot)
	})
	if err != nil {
		return fmt.Errorf("seeding the front-end choices: %w", err)
	}
	return nil
}

// seedFrontEndChoices writes the seeded front-end choices over the snapshot's row.
func (a *AutoMergeSwitches) seedFrontEndChoices(tx *firestore.Transaction, repositories []string, named map[string]bool, read snapshot) error {
	row, _, err := read(tx)
	if err != nil {
		return err
	}
	if raw, stored := row[frontEndSeededField]; stored {
		seeded, ok := raw.(bool)
		if !ok {
			return fmt.Errorf("%q is not a boolean", frontEndSeededField)
		}
		if seeded {
			return nil
		}
	}
	saved, err := choicesOf(row, frontEndChoicesField)
	if err != nil {
		return err
	}
	rawChoices, _ := row[frontEndChoicesField].(map[string]any)
	choices := map[string]any{}
	for name, value := range rawChoices {
		choices[name] = value
	}
	for _, repository := range repositories {
		if !ValidRepository(repository) {
			continue
		}
		key := strings.ToLower(repository)
		if _, exists := saved[key]; exists {
			continue
		}
		choices[key] = !named[key]
	}
	write := map[string]any{frontEndChoicesField: choices, frontEndSeededField: true}
	if len(row) == 0 {
		write[enabledField] = true
	}
	return tx.Set(a.doc(), write, firestore.MergeAll)
}

// frontEndRepositoriesOf reads the repositories named in the
// WINGMAN_FRONT_END_PATHS setting, as lower-case names. An unreadable setting
// reports false so every repository starts off.
func frontEndRepositoriesOf(setting string) (map[string]bool, bool) {
	named := map[string]bool{}
	if setting == "" {
		return named, true
	}
	var byRepo map[string][]string
	if err := json.Unmarshal([]byte(setting), &byRepo); err != nil {
		return nil, false
	}
	for repository := range byRepo {
		named[strings.ToLower(repository)] = true
	}
	return named, true
}

// repositoryChoiceWrite is the merge that saves repository's choice over row in
// field. MergeAll keeps every key a write does not name, so another spelling of
// the same repository is deleted by name.
func repositoryChoiceWrite(row map[string]any, repository string, enabled bool, field string) map[string]any {
	key := strings.ToLower(repository)
	choices := map[string]any{}
	saved, _ := row[field].(map[string]any)
	for name := range saved {
		if strings.EqualFold(name, key) {
			choices[name] = firestore.Delete
		}
	}
	choices[key] = enabled
	write := map[string]any{field: choices}
	if len(row) == 0 {
		write[enabledField] = true
	}
	return write
}

// RecordEscape records the escaped PR the latch names, reporting whether this is
// the first record of it: the first escape holds auto-merge off until the owner
// switches it on again, so a later one does not replace it, and a PR the owner
// has already acknowledged does not latch again. The latched escape seen again
// with a PR naming it now does take that PR's number, and is not a first record.
func (a *AutoMergeSwitches) RecordEscape(ctx context.Context, e dispatcher.MergeEscape) (bool, error) {
	fresh := false
	err := a.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		fresh = false
		row, exists, err := a.escapeSnapshot(tx)
		if err != nil {
			return err
		}
		if latched := escapedOf(row); latched.PR > 0 {
			// The same escape seen again may name the PR that takes it back now
			// that one is open: a red main's revert can open on a later poll.
			if latched.Repo == e.Repo && latched.PR == e.PR && latched.Reason == e.Reason && e.By > 0 && latched.By != e.By {
				return tx.Set(a.doc(), map[string]any{escapedByField: int64(e.By)}, firestore.MergeAll)
			}
			return nil
		}
		if slices.Contains(clearedOf(row), dispatcher.EscapeKey(e.Repo, e.PR)) {
			return nil
		}
		fresh = true
		write := map[string]any{
			escapedPRField:     int64(e.PR),
			escapedRepoField:   e.Repo,
			escapedByField:     int64(e.By),
			escapedReasonField: e.Reason,
			escapedAtField:     e.At,
		}
		if !exists {
			write[enabledField] = true
		}
		return tx.Set(a.doc(), write, firestore.MergeAll)
	})
	if err != nil {
		return false, fmt.Errorf("recording the escaped pull request: %w", err)
	}
	return fresh, nil
}
