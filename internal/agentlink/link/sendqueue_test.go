package link

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func key(id string) requestKey {
	return requestKey{origin: "service", id: id}
}

// drain takes everything the writer would write, in the order it would write
// it, and returns the identifier each message belonged to.
func drain(s *sendQueues) []string {
	var order []string
	for {
		item, ok := s.take()
		if !ok {
			return order
		}
		order = append(order, item.key.id)
		s.written()
	}
}

func TestSendQueuesRotateBetweenRequests(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	// One request queues a burst; a sibling queues a single message after it.
	// Without rotation the sibling waits for the whole burst.
	for i := 0; i < 5; i++ {
		require.NoError(s.offer(key("busy"), []byte("x"), 8, true))
	}
	require.NoError(s.offer(key("quiet"), []byte("x"), 8, true))

	require.Equal([]string{"busy", "quiet", "busy", "busy", "busy", "busy"}, drain(s))
}

func TestSendQueuesInterposeAtMostOneMessagePerSibling(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	// Fairness is an ordering discipline: with three requests each holding
	// output, no request may take two turns before every other has taken one.
	for _, id := range []string{"a", "b", "c"} {
		for i := 0; i < 3; i++ {
			require.NoError(s.offer(key(id), []byte("x"), 8, true))
		}
	}

	require.Equal([]string{"a", "b", "c", "a", "b", "c", "a", "b", "c"}, drain(s))
}

func TestSendQueuesKeepOrderWithinOneRequest(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	for _, payload := range []string{"first", "second", "third"} {
		require.NoError(s.offer(key("a"), []byte(payload), 8, true))
	}
	// The terminal result is queued behind that request's own content and
	// never dispatched around it.
	require.NoError(s.offer(key("a"), []byte("result"), 8, false))

	var written []string
	for {
		item, ok := s.take()
		if !ok {
			break
		}
		written = append(written, string(item.data))
		s.written()
	}
	require.Equal([]string{"first", "second", "third", "result"}, written)
}

func TestSendQueuesHoldBackTheTerminalSlot(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	const capacity = 4
	// Content may fill every slot but the last.
	for i := 0; i < capacity-1; i++ {
		require.NoError(s.offer(key("a"), []byte("x"), capacity, true))
	}
	require.ErrorIs(s.offer(key("a"), []byte("x"), capacity, true), errWriteQueueFull)

	// The outcome still fits, which is the whole point of holding it back.
	require.NoError(s.offer(key("a"), []byte("result"), capacity, false))
	require.ErrorIs(s.offer(key("a"), []byte("result"), capacity, false), errWriteQueueFull)
}

func TestSendQueuesIsolateOneRequestsOverflow(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	const capacity = 2
	require.NoError(s.offer(key("slow"), []byte("x"), capacity, true))
	require.ErrorIs(s.offer(key("slow"), []byte("x"), capacity, true), errWriteQueueFull)

	// A full queue is that one request's problem. Its sibling is unaffected,
	// which is the isolation claim.
	require.NoError(s.offer(key("fast"), []byte("x"), capacity, true))
}

func TestSendQueuesServiceControlAhead(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	for i := 0; i < 4; i++ {
		require.NoError(s.offer(key("busy"), []byte("x"), 8, true))
	}
	// A cancel for the request whose backlog is the problem must not queue
	// behind that backlog, or it could never stop it.
	require.NoError(s.offerControl(key("busy"), []byte("cancel"), 4))

	item, ok := s.take()
	require.True(ok)
	require.Equal("cancel", string(item.data))
}

func TestSendQueuesReserveAControlSlotPerRequest(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	const capacity = 2
	// Every request is entitled to one control action whatever the depth, so
	// routine cleanup fits by construction rather than by luck.
	for i := 0; i < capacity+5; i++ {
		require.NoError(s.offerControl(key(string(rune('a'+i))), []byte("cancel"), capacity))
	}
}

func TestSendQueuesRefuseControlBeyondTheReservation(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	const capacity = 2
	// The first action for a request uses its reservation; further ones
	// contend for the base capacity.
	require.NoError(s.offerControl(key("a"), []byte("cancel"), capacity))
	require.NoError(s.offerControl(key("a"), []byte("cancel"), capacity))
	require.NoError(s.offerControl(key("a"), []byte("cancel"), capacity))
	require.ErrorIs(s.offerControl(key("a"), []byte("cancel"), capacity), errControlQueueFull)
}

func TestSendQueuesReturnTheReservationOnceWritten(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	require.NoError(s.offerControl(key("a"), []byte("cancel"), 1))
	item, ok := s.take()
	require.True(ok)
	require.True(item.reserved)
	s.written()

	// The request's entitlement is restored, so a later cleanup for the same
	// request is not refused because an earlier one existed.
	require.NoError(s.offerControl(key("a"), []byte("cleanup"), 1))
}

func TestSendQueuesReportProgressToWaiters(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	require.NoError(s.offer(key("a"), []byte("x"), 1, false))
	progress := s.progressSignal()
	select {
	case <-progress:
		t.Fatal("no item has left a queue yet")
	default:
	}

	_, ok := s.take()
	require.True(ok)
	select {
	case <-progress:
	default:
		t.Fatal("a waiter must be woken once a slot is freed")
	}
}

func TestSendQueuesDrainedOnlyWhenNothingIsInFlight(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	require.NoError(s.offer(key("a"), []byte("x"), 4, false))
	drained := s.drainedSignal()
	select {
	case <-drained:
		t.Fatal("a queued message is not a drained link")
	default:
	}

	_, ok := s.take()
	require.True(ok)
	// Taken but not yet written. An empty queue is not a drained link: the
	// message is on its way to the socket and the Close frame must follow it.
	select {
	case <-drained:
		t.Fatal("a message in flight is not a drained link")
	default:
	}

	s.written()
	select {
	case <-drained:
	default:
		t.Fatal("the link is drained once the last message has been written")
	}
}

func TestSendQueuesDrainedImmediatelyWhenEmpty(t *testing.T) {
	s := newSendQueues()
	select {
	case <-s.drainedSignal():
	default:
		t.Fatal("a link with nothing queued is already drained")
	}
}

func TestSendQueuesReleaseWaitersOnClose(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	require.NoError(s.offer(key("a"), []byte("x"), 4, false))
	drained := s.drainedSignal()
	progress := s.progressSignal()

	s.close()

	// A waiter left parked on a link that has ended would wait for a writer
	// that is gone.
	select {
	case <-drained:
	default:
		t.Fatal("close must release a drain waiter")
	}
	select {
	case <-progress:
	default:
		t.Fatal("close must release a request waiting for room")
	}
	require.ErrorIs(s.offer(key("a"), []byte("x"), 4, false), errLinkClosed)
	require.ErrorIs(s.offerControl(key("a"), []byte("x"), 4), errLinkClosed)
}

func TestSendQueuesDropARetiredRequestOnceDrained(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	require.NoError(s.offer(key("a"), []byte("result"), 4, false))
	// Retirement does not discard what is still queued: the result that ended
	// the request is usually still in it.
	s.retire(key("a"))
	require.Len(s.queues, 1)

	item, ok := s.take()
	require.True(ok)
	require.Equal("result", string(item.data))
	s.written()
	require.Empty(s.queues, "a drained, retired request must not be kept")
}

func TestSendQueuesDropAnEmptyRetiredRequestAtOnce(t *testing.T) {
	s := newSendQueues()
	s.retire(key("never-used"))
	require.Empty(t, s.queues)
}

func TestSendQueuesLeaveNothingBehindWhenAnOfferIsRefused(t *testing.T) {
	require := require.New(t)
	s := newSendQueues()

	// A zero-capacity offer is refused before anything is queued. The
	// identifier may never be retired -- a request whose first message could
	// not be sent was never started -- so the refusal must not create state
	// that nobody will ever claim.
	require.ErrorIs(s.offer(key("never-started"), []byte("x"), 1, true), errWriteQueueFull)
	require.Empty(s.queues)
}
