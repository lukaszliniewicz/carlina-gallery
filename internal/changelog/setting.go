package changelog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/jackc/pgx/v5"
)

// Kinds of settings, which an entry names.
const (
	// The settings of the whole gallery have the name of their topic.
	Importing   = "importing"
	Previews    = "previews"
	Faces       = "faces"
	Map         = "map"
	Nextcloud   = "nextcloud"
	SearchModel = "search_model"

	// Library is its name.
	Library  = "library"
	TimeZone = "time_zone"
	Search   = "search"
	Member   = "member"

	// Folder is also what an entry is about if somebody has made, moved or deleted one.
	Folder = "folder"
	Rules  = "rules"
)

// SettingChange is a change of something about the gallery.
type SettingChange struct {
	Of string
	// ID says which one if there are several.
	ID   string
	Name string
	// Before and After are what it takes to put it back, or nil for something that is
	// not there.
	Before, After any
	// ForGood says that there is no way back.
	ForGood bool
}

// SettingStep takes the change of a setting back.
type SettingStep struct {
	Of     string          `json:"of"`
	ID     string          `json:"id,omitempty"`
	Before json.RawMessage `json:"before"`
	After  json.RawMessage `json:"after"`
}

// LogSetting writes down that a program has changed a setting. For the session of a
// browser it does nothing, and also if everything is as it was.
func LogSetting(ctx context.Context, transaction pgx.Tx, userID, sessionID string, setting SettingChange) error {
	before, err := json.Marshal(setting.Before)
	if err != nil {
		return fmt.Errorf("log a setting: %w", err)
	}
	after, err := json.Marshal(setting.After)
	if err != nil {
		return fmt.Errorf("log a setting: %w", err)
	}
	if taken, takesBack := ctx.Value(back{}).(takingBack); takesBack {
		if taken.step.Of == setting.Of && taken.step.ID == setting.ID && !Same(before, taken.step.After) {
			return ErrChangedSince
		}
		return nil
	}
	if bytes.Equal(before, after) || ctx.Value(quietly{}) != nil {
		return nil
	}
	var program bool
	if err := transaction.QueryRow(ctx, `SELECT EXISTS (SELECT FROM carlina.programs WHERE session_id = NULLIF($1, '')::uuid)`, sessionID).Scan(&program); err != nil {
		return fmt.Errorf("see who changes a setting: %w", err)
	}
	if !program {
		return nil
	}
	if err := Hold(ctx, transaction, Actor{UserID: userID, ProgramID: sessionID}); err != nil {
		return err
	}
	what := "changed"
	switch {
	case setting.Before == nil:
		what = "created"
	case setting.After == nil:
		what = "deleted"
	}
	var changeID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.change_log (session_id, user_id, about, change, photos, sample)
		VALUES ($1::uuid, $2::uuid, $3, $4, 0, '{}') RETURNING change_id::text`, sessionID, userID, Setting,
		map[string]string{"what": what, "of": setting.Of, "name": setting.Name}).Scan(&changeID); err != nil {
		return fmt.Errorf("log a setting: %w", err)
	}
	if setting.ForGood {
		return nil
	}
	if _, err := transaction.Exec(ctx, `INSERT INTO carlina.change_log_undo (change_id, photos, change) VALUES ($1::uuid, '{}', $2)`,
		changeID, SettingStep{Of: setting.Of, ID: setting.ID, Before: before, After: after}); err != nil {
		return fmt.Errorf("log how to take a setting back: %w", err)
	}
	return nil
}

type quietly struct{}

// Quietly keeps LogSetting from writing about what is part of another change.
func Quietly(ctx context.Context) context.Context { return context.WithValue(ctx, quietly{}, true) }

type back struct{}

type takingBack struct {
	change string
	step   SettingStep
}

// TakingBack is for what takes back an entry of the log. LogSetting then writes nothing,
// and returns ErrChangedSince if the setting is no longer as the step has left it. It
// sees that under the locks of the change, so nobody can be faster.
func TakingBack(ctx context.Context, change string, step SettingStep) context.Context {
	return context.WithValue(ctx, back{}, takingBack{change, step})
}

// TakenBackIn is the ID of the entry that TakingBack has, for work that goes on later.
func TakenBackIn(ctx context.Context) string {
	taken, _ := ctx.Value(back{}).(takingBack)
	return taken.change
}

// Same compares records. The database has an order of its own for what is in one.
func Same(one, other []byte) bool {
	var first, second any
	return json.Unmarshal(one, &first) == nil && json.Unmarshal(other, &second) == nil && reflect.DeepEqual(first, second)
}
