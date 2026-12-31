package agent

// fakeStream 是 provider.Stream 的测试替身，供 cache_test 与
// eino_bridge_test（-tags eino）共用，故不带 build tag。

import (
	"io"

	"github.com/flint-way/core/provider"
)

type fakeStream struct {
	events []*provider.StreamEvent
	i      int
}

func (s *fakeStream) Next() (*provider.StreamEvent, error) {
	if s.i >= len(s.events) {
		return nil, io.EOF
	}
	ev := s.events[s.i]
	s.i++
	return ev, nil
}
func (s *fakeStream) Close() error { return nil }
