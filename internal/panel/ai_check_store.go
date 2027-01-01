package panel

// patchStatus 改预检记录状态。
func (s *aiCheckStore) patchStatus(id, status string) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.items[id]
	if !ok {
		return
	}
	c.Status = status
	s.items[id] = c
	s.saveLocked()
}

// consume 把预检占给某条部署单。占住之后别人拿同一份预检来提，一律拒绝。
func (s *aiCheckStore) consume(id, deploymentID string) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.items[id]
	if !ok {
		return
	}
	c.Status = "consumed"
	c.ConsumedBy = deploymentID
	s.items[id] = c
	s.saveLocked()
}

// release 部署单被取消时把预检还回去，AI 不用重新传一遍包。
func (s *aiCheckStore) release(id, deploymentID string) {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.items[id]
	if !ok || c.ConsumedBy != deploymentID {
		return
	}
	c.Status = "passed"
	c.ConsumedBy = ""
	s.items[id] = c
	s.saveLocked()
}
