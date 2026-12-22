// SPDX-License-Identifier: Apache-2.0

package connector

import "sync"

// sentReactionSet remembers client ids of reactions sent from Matrix. Zalo
// echoes each one back, and replaying the clear half of a changed reaction
// would briefly remove the new one.
type sentReactionSet struct {
	mu    sync.Mutex
	ids   map[string]struct{}
	order []string
}

func (s *sentReactionSet) add(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ids == nil {
		s.ids = make(map[string]struct{})
	}
	s.ids[id] = struct{}{}
	s.order = append(s.order, id)
	if len(s.order) > maxSentReactions {
		delete(s.ids, s.order[0])
		s.order = s.order[1:]
	}
}

func (s *sentReactionSet) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ids, id)
}

func (s *sentReactionSet) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.ids[id]
	return ok
}
