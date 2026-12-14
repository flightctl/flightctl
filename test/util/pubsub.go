package util

import (
	"context"
	"maps"
	"slices"

	"github.com/flightctl/flightctl/pkg/queues"
)

type testTopic struct {
	provider *testProvider
	name     string
}

type testSubscription struct {
	messages chan []byte
	done     <-chan struct{}
	cancel   context.CancelFunc
}

func (s *testSubscription) Close() { s.cancel() }

func (topic testTopic) Close() {}

func (topic testTopic) Subscribe(ctx context.Context, handler queues.PubSubHandler) (queues.Subscription, error) {
	t := topic.provider
	t.pubsubMu.Lock()
	ctx, cancel := context.WithCancel(ctx)
	sub := &testSubscription{messages: make(chan []byte, 20), done: ctx.Done(), cancel: cancel}
	if t.stopped.Load() {
		t.pubsubMu.Unlock()
		cancel()
		return sub, nil
	}
	if t.subscribers[topic.name] == nil {
		t.subscribers[topic.name] = make(map[*testSubscription]struct{})
	}
	t.subscribers[topic.name][sub] = struct{}{}
	t.wg.Add(1)
	t.pubsubMu.Unlock()
	go func() {
		defer t.wg.Done()
		defer func() {
			cancel()
			t.pubsubMu.Lock()
			delete(t.subscribers[topic.name], sub)
			t.pubsubMu.Unlock()
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.done:
				return
			case payload := <-sub.messages:
				if err := handler(ctx, payload, t.log); err != nil {
					t.log.WithError(err).Error("handling broadcast message")
				}
			}
		}
	}()
	return sub, nil
}

func (topic testTopic) Publish(ctx context.Context, payload []byte) error {
	t := topic.provider
	t.pubsubMu.Lock()
	subs := slices.Collect(maps.Keys(t.subscribers[topic.name]))
	t.pubsubMu.Unlock()
	for _, sub := range subs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.done:
			return nil
		case <-sub.done:
		case sub.messages <- payload:
		}
	}
	return nil
}
