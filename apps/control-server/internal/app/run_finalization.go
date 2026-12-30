package app

import (
	"context"
	"log"
	"sync"
	"time"
)

// Finalization is still part of the workspace lease. Publishing its phase before
// taking the snapshot makes the wait visible without allowing the next turn to
// mutate the files that belong to this checkpoint.
func (s *Server) beginRunFinalization(runID, conversationID string) func() {
	s.runFinalizationMu.Lock()
	if s.runFinalizations == nil {
		s.runFinalizations = make(map[string]string)
	}
	s.runFinalizations[conversationID] = runID
	s.runFinalizationMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.runFinalizationMu.Lock()
			if s.runFinalizations[conversationID] == runID {
				delete(s.runFinalizations, conversationID)
			}
			s.runFinalizationMu.Unlock()
		})
	}
}

func (s *Server) finalizeRunCheckpoint(runID, conversationID, prompt string) {
	started := time.Now()

	s.appendEvent(runID, conversationID, "run.finalizing", mustJSON(map[string]string{"phase": "checkpoint"}))
	s.broadcastConversationStateEvent(stEvConversationActivity, conversationID)
	log.Printf("[checkpoint] phase=start run=%s conversation=%s", runID, conversationID)
	err := s.createConversationCheckpoint(context.Background(), conversationID, runID, prompt)
	if err != nil {
		log.Printf("create conversation checkpoint for run %s: %v", runID, err)
	}
	log.Printf("[checkpoint] phase=complete run=%s conversation=%s elapsed_ms=%d error=%v", runID, conversationID, time.Since(started).Milliseconds(), err)
}

func (s *Server) finalizingRunIDForConversation(conversationID string) string {
	s.runFinalizationMu.Lock()
	defer s.runFinalizationMu.Unlock()
	return s.runFinalizations[conversationID]
}
