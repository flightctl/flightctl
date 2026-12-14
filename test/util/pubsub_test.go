package util

import (
	"context"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestTestProviderPubSub(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	provider := NewTestProvider(logrus.New())
	t.Cleanup(func() { provider.Stop(); provider.Wait() })

	subscribe := func(topic string) <-chan string {
		subscriber, err := provider.NewPubSubSubscriber(ctx, topic)
		require.NoError(t, err)
		messages := make(chan string, 2)
		sub, err := subscriber.Subscribe(ctx, func(_ context.Context, payload []byte, _ logrus.FieldLogger) error {
			messages <- string(payload)
			return nil
		})
		require.NoError(t, err)
		t.Cleanup(sub.Close)
		return messages
	}
	publish := func(topic, message string) {
		publisher, err := provider.NewPubSubPublisher(ctx, topic)
		require.NoError(t, err)
		defer publisher.Close()
		require.NoError(t, publisher.Publish(ctx, []byte(message)))
	}

	firstRender := subscribe("rendered")
	secondRender := subscribe("rendered")
	policy := subscribe("policy")
	publish("rendered", "version 1")
	publish("policy", "new policy")
	publish("rendered", "version 2")
	for _, messages := range []<-chan string{firstRender, secondRender} {
		require.Equal(t, "version 1", receiveQueueMessage(t, ctx, messages))
		require.Equal(t, "version 2", receiveQueueMessage(t, ctx, messages))
	}
	require.Equal(t, "new policy", receiveQueueMessage(t, ctx, policy))
}
