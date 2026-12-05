package domain

import (
	"context"
)

// SettingsStore keeps cluster-wide settings by scope ("core", or a module's
// name). Values are strings, checked against the scope's definitions.
type SettingsStore interface {
	GetSettings(ctx context.Context, scope string) (map[string]string, error)
	PutSettings(ctx context.Context, scope string, values map[string]string) error
}
