package api

import (
	"context"

	"github.com/flatrun/agent/internal/ai"
)

func (s *Server) setReviewAIProvider(provider ai.Provider) {
	s.aiProviderMu.Lock()
	defer s.aiProviderMu.Unlock()
	if s.aiProviderCancel != nil {
		s.aiProviderCancel()
	}
	s.aiProvider = provider
	s.aiProviderContext, s.aiProviderCancel = context.WithCancel(context.Background())
}

func (s *Server) currentAIProvider() ai.Provider {
	s.aiProviderMu.RLock()
	defer s.aiProviderMu.RUnlock()
	return s.aiProvider
}

func (s *Server) beginReviewModel(parent context.Context) (ai.Provider, context.Context, func()) {
	s.aiProviderMu.RLock()
	defer s.aiProviderMu.RUnlock()
	ctx, cancel := context.WithCancel(parent)
	stop := func() bool { return false }
	if s.aiProviderContext != nil {
		stop = context.AfterFunc(s.aiProviderContext, cancel)
	}
	return s.aiProvider, ctx, func() { stop(); cancel() }
}
