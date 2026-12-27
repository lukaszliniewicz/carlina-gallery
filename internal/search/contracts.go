package search

import "context"

// TextEmbedder turns a query into a vector of the given space. It refuses when
// the provider of the space has changed since the space was read.
type TextEmbedder interface {
	EmbedText(context.Context, Space, string) ([]float32, error)
}

type AdministrationService interface {
	ListProviders(context.Context) ([]ProviderProfile, error)
	ListSpaces(context.Context) ([]Space, error)
	ListRuns(context.Context, string, string) ([]Run, error)
	CreateRun(context.Context, CreateRunRequest) (Run, error)
	CancelRun(context.Context, string, string, string) (Run, error)
	ActivateRun(context.Context, string, string, string) (Run, error)
	PurgeRun(context.Context, string, string, string) (Run, error)
}
