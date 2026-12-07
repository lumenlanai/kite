package ext

type EngineOptions struct {
	UseRawPath bool
}

type EngineOptionsProvider interface {
	EngineOptions() EngineOptions
}
