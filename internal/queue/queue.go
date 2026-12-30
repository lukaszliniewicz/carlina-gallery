// Package queue lets AI models describe photos, for days if there are many.
//
// An entry says which photos, what a model is asked about them, and who does the
// work: programs of the person, or the gallery itself with a provider. A worker
// claims some photos for some minutes and hands in what it has seen. If it stops in
// the middle, its photos go back to the others who wait.
//
// Every claim and every result checks what the person may do with the photo at that
// moment. A detail that a photo has already, from another entry or from a person, is
// not asked for again, unless the entry says so.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

// Actor is a person, with the session in which they or their program ask.
type Actor = photochanges.Actor

// ErrNotFound is the answer for an entry that is gone or of somebody else.
var ErrNotFound = errors.New("the queue has no such entry")

// Service keeps the queue.
type Service struct {
	pool    *pgxpool.Pool
	lists   *photolist.Repository
	changes *photochanges.Service
	passed  passed
}

func New(pool *pgxpool.Pool, lists *photolist.Repository, changes *photochanges.Service) *Service {
	return &Service{pool: pool, lists: lists, changes: changes}
}

// Writer is an AI service that the gallery asks itself, with one of its models. An
// empty one stands for the programs of the person. In JSON, they are "programs".
type Writer struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (writer Writer) MarshalJSON() ([]byte, error) {
	if writer == (Writer{}) {
		return []byte(`"programs"`), nil
	}
	type plain Writer
	return json.Marshal(plain(writer))
}

func (writer *Writer) UnmarshalJSON(text []byte) error {
	*writer = Writer{}
	if string(text) == `"programs"` {
		return nil
	}
	type plain Writer
	if err := json.Unmarshal(text, (*plain)(writer)); err != nil {
		return err
	}
	if *writer == (Writer{}) {
		return errors.New(`the writer is "programs", or a provider with a model`)
	}
	return nil
}

// Order is what somebody wants to have described.
type Order struct {
	Name string `json:"name"`
	// Selection is that of the lists. An empty object means all photos.
	Selection json.RawMessage `json:"selection"`
	// Details are those of the package descriptions.
	Details []string `json:"details"`
	Writer  Writer   `json:"writer"`
	// Language is that of the captions, for example "en" or "pl".
	Language     string `json:"language"`
	Instructions string `json:"instructions,omitempty"`
	// Condition says in words which of the photos are wanted. The model skips others.
	Condition string `json:"condition,omitempty"`
	// Facts are what a model is told besides the picture: "date", "place", "folder"
	// and "tags", which are those of people.
	Facts []string `json:"facts"`
	// Size is "medium" or "large".
	Size media.PreviewSize `json:"size"`
	// Trial is how many photos from all over the selection come first. The others
	// wait until somebody has looked at the results.
	Trial *int `json:"trial"`
	// Live adds photos that come into the selection later.
	Live bool `json:"live"`
	// Again asks also for details that a model has described before.
	Again bool `json:"again"`
}

var facts = []string{"date", "place", "folder", "tags"}

const (
	longestOrderName    = 200
	longestInstructions = 2000
	maximumTrial        = 1000
)

// check says what is wrong with an order, and tidies up what is right.
func (order *Order) check() error {
	var err error
	if order.Name, err = tidy("the name", order.Name, 1, longestOrderName); err != nil {
		return err
	}
	if order.Instructions, err = tidy("the instructions", order.Instructions, 0, longestInstructions); err != nil {
		return err
	}
	if order.Condition, err = tidy("the condition", order.Condition, 0, 500); err != nil {
		return err
	}
	if len(order.Selection) == 0 {
		return photolist.InputError("say which photos with a selection")
	}
	if _, err := photolist.ParseSelection(asSelection(order.Selection)); err != nil {
		return err
	}
	if order.Details, err = some("details", order.Details, details); err != nil {
		return err
	}
	if len(order.Details) == 0 {
		return photolist.InputError("say which details a model is to describe")
	}
	if order.Facts, err = some("facts", order.Facts, facts); err != nil {
		return err
	}
	code, err := language.Parse(order.Language)
	if err != nil || code == language.Und {
		return photolist.InputError(`the language has to be a code such as "en"`)
	}
	order.Language = code.String()
	if order.Size != media.PreviewMedium && order.Size != media.PreviewLarge {
		return photolist.InputError(`the size of the pictures has to be "medium" or "large"`)
	}
	if order.Trial != nil && (*order.Trial < 1 || *order.Trial > maximumTrial) {
		return photolist.InputError(fmt.Sprintf("a trial has from 1 to %d photos", maximumTrial))
	}
	return order.Writer.check()
}

// asSelection returns the text of a selection as lists read it.
func asSelection(given json.RawMessage) string {
	if text := string(given); strings.Join(strings.Fields(text), "") != "{}" {
		return text
	}
	return ""
}

func (writer *Writer) check() error {
	if *writer == (Writer{}) {
		return nil
	}
	if writer.Provider == "" {
		return photolist.InputError("say which provider is to describe the photos")
	}
	var err error
	writer.Model, err = tidy("the name of the model", writer.Model, 1, providers.MaximumModelNameLength)
	return err
}

// details are in the order in which a model is asked for them.
var details = []string{descriptions.Caption, descriptions.Tags, descriptions.Text, descriptions.Landmarks}

// some returns the chosen ones of all, in their order.
func some(what string, chosen, all []string) ([]string, error) {
	for _, one := range chosen {
		if !slices.Contains(all, one) {
			return nil, photolist.InputError(fmt.Sprintf(`the %s can be "%s"`, what, strings.Join(all, `", "`)))
		}
	}
	return slices.DeleteFunc(slices.Clone(all), func(one string) bool { return !slices.Contains(chosen, one) }), nil
}

// tidy checks the length of a text from outside in letters.
func tidy(what, text string, shortest, longest int) (string, error) {
	text = norm.NFC.String(strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(text, ""), "\x00", "")))
	length := utf8.RuneCountInString(text)
	if length < shortest {
		return "", photolist.InputError(what + " is missing")
	}
	if length > longest {
		return "", photolist.InputError(fmt.Sprintf("%s has %d letters and can have %d", what, length, longest))
	}
	return text, nil
}

// entry is a row of carlina.queue_entries, as work on photos needs it.
type entry struct {
	ID           string
	Details      []string
	Language     string
	Instructions string
	Condition    string
	Facts        []string
	Size         media.PreviewSize
	// Since is the time of the oldest result that counts.
	Since time.Time
}

// entryColumns are those of an entry. Results from the beginning of time count,
// unless they are to be made again.
const entryColumns = `entry.entry_id::text, entry.details, entry.language, entry.instructions, entry.condition, entry.facts, entry.size,
	CASE WHEN entry.again THEN entry.created_at ELSE '0001-01-01Z' END`

func (entry *entry) fields() []any {
	return []any{&entry.ID, &entry.Details, &entry.Language, &entry.Instructions, &entry.Condition, &entry.Facts, &entry.Size, &entry.Since}
}

// missing returns the details of an entry that photos lack. A photo that lacks
// nothing has an empty list.
func missing(ctx context.Context, transaction pgx.Tx, entry entry, photos []string) (map[string][]string, error) {
	rows, _ := transaction.Query(ctx, `
		SELECT asset.asset_id::text, ARRAY(
			SELECT wanted.detail FROM unnest($2::text[]) WITH ORDINALITY AS wanted (detail, place)
			WHERE NOT EXISTS (
				SELECT FROM carlina.known_details AS known
				WHERE known.asset_id = asset.asset_id AND known.revision_id = asset.current_revision_id
				  AND known.detail = wanted.detail AND known.made_at >= $3)
			ORDER BY wanted.place)
		FROM carlina.assets AS asset WHERE asset.asset_id = ANY($1::uuid[])`, photos, entry.Details, entry.Since)
	lacks := map[string][]string{}
	var id string
	var details []string
	if _, err := pgx.ForEachRow(rows, []any{&id, &details}, func() error {
		lacks[id] = slices.Clone(details)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read what photos lack: %w", err)
	}
	return lacks, nil
}

// mayChangeSQL is true for the entries of a person, and for all if they are an
// administrator, who answers for the computer and the bills.
const mayChangeSQL = `(entry.user_id = @person::uuid OR EXISTS (
	SELECT FROM carlina.users WHERE user_id = @person::uuid AND system_role = 'admin' AND state = 'active'))`
