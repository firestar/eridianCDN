package store

import (
	"context"
	"log/slog"
)

// Service owns the Store for a controller process's lifetime: it opens the
// database (running migrations), recovers jobs abandoned by a previous run,
// then holds the store open until shutdown. Lifecycle stops it last among the
// controller's services because it is listed first.
type Service struct {
	Path    string
	Options Options
	Logger  *slog.Logger

	ready chan struct{}
	st    *Store
}

// NewService returns a store service for the database at path.
func NewService(path string, log *slog.Logger) *Service {
	return &Service{Path: path, Logger: log, ready: make(chan struct{})}
}

func (s *Service) Name() string { return "controller.store" }

// Ready is closed once the store is open and recovered.
func (s *Service) Ready() <-chan struct{} { return s.ready }

// Store returns the open store; nil until Ready is closed.
func (s *Service) Store() *Store {
	select {
	case <-s.ready:
		return s.st
	default:
		return nil
	}
}

func (s *Service) Run(ctx context.Context) error {
	opts := s.Options
	if opts.Logger == nil {
		opts.Logger = s.Logger
	}
	st, err := Open(ctx, s.Path, opts)
	if err != nil {
		return err
	}
	n, err := st.RecoverJobs(ctx)
	if err != nil {
		st.Close()
		return err
	}
	if n > 0 && s.Logger != nil {
		s.Logger.Warn("recovered jobs interrupted by previous shutdown", "count", n)
	}
	s.st = st
	close(s.ready)
	<-ctx.Done()
	return st.Close()
}
