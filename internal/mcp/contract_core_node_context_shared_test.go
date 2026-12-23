package mcp

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type contractCoreLookupSpy struct {
	graph.Reader
	calls, legacyCalls int
	limit              int
	seenContext        context.Context
	lookupError        error
	cancel             context.CancelFunc
}

func (s *contractCoreLookupSpy) begin(ctx context.Context) error {
	s.calls++
	s.seenContext = ctx
	if s.cancel != nil {
		s.cancel()
	}
	return s.lookupError
}
func (s *contractCoreLookupSpy) FindNodesByNameContaining(substr string, limit int) []*graph.Node {
	s.legacyCalls++
	return s.Reader.FindNodesByNameContaining(substr, limit)
}
func (s *contractCoreLookupSpy) FindNodesByNameContainingFilteredContext(ctx context.Context, substr string, limit int, filter graph.NameSearchFilter) ([]*graph.Node, error) {
	if err := s.begin(ctx); err != nil {
		return nil, err
	}
	s.limit = limit
	return graph.FindNodesByNameContainingFilteredContext(ctx, s.Reader, substr, limit, filter)
}
func (s *contractCoreLookupSpy) FindNodesByNameContext(ctx context.Context, name string) ([]*graph.Node, error) {
	if err := s.begin(ctx); err != nil {
		return nil, err
	}
	return s.FindNodesByName(name), nil
}
func (s *contractCoreLookupSpy) FindNodesByNameContainingContext(ctx context.Context, name string, limit int) ([]*graph.Node, error) {
	if err := s.begin(ctx); err != nil {
		return nil, err
	}
	s.limit = limit
	return s.Reader.FindNodesByNameContaining(name, limit), nil
}
func (s *contractCoreLookupSpy) GetNodeContext(ctx context.Context, id string) (*graph.Node, error) {
	if err := s.begin(ctx); err != nil {
		return nil, err
	}
	return s.GetNode(id), nil
}
func (s *contractCoreLookupSpy) GetNodesByIDsContext(ctx context.Context, ids []string) (map[string]*graph.Node, error) {
	if err := s.begin(ctx); err != nil {
		return nil, err
	}
	return s.GetNodesByIDs(ids), nil
}
