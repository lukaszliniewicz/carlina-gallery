package search

import "context"

type QueryService interface {
	Search(context.Context, string, string, SearchOptions) ([]Result, error)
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
