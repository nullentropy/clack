package chat

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func timelineHas(s *Store, channel string, ts TS) bool {
	msgs, _ := s.Timeline(channel)
	return slices.ContainsFunc(msgs, func(m Message) bool { return m.TS == ts })
}

func threadHas(s *Store, channel string, thread, ts TS) bool {
	return slices.ContainsFunc(s.Thread(channel, thread), func(m Message) bool { return m.TS == ts })
}

func TestReconnectFetchesMessagesSentWhileDisconnected(t *testing.T) {
	parent, before, gap, reply := TS("1700000001.000000"), TS("1700000002.000000"), TS("1700000003.000000"), TS("1700000004.000000")
	drop := make(chan struct{})
	b := &fakeBackend{
		history: []Message{{TS: parent, User: "U1", Text: "parent", Replies: 1}, {TS: before, User: "U1", Text: "before"}},
		replies: []Message{{TS: parent, ThreadTS: parent, User: "U1", Text: "parent"}},
	}
	b.listen = func(ctx context.Context, emit func(Event)) error {
		emit(Link{State: Connected})
		select {
		case <-drop:
		case <-ctx.Done():
			return nil
		}
		emit(Link{State: Connecting})
		emit(Link{State: Connected})
		<-ctx.Done()
		return nil
	}
	s, _ := startStore(t, b)
	s.Load(context.Background(), "C1")
	s.LoadThread(context.Background(), "C1", parent)
	waitFor(t, "history", func() bool { return timelineHas(s, "C1", before) && threadHas(s, "C1", parent, parent) })

	b.mu.Lock()
	b.history = append(b.history, Message{TS: gap, User: "U1", Text: "sent while offline"})
	b.replies = append(b.replies, Message{TS: reply, ThreadTS: parent, User: "U1", Text: "reply while offline"})
	b.mu.Unlock()
	close(drop)

	waitFor(t, "the message sent while disconnected", func() bool { return timelineHas(s, "C1", gap) })
	waitFor(t, "the reply sent while disconnected", func() bool { return threadHas(s, "C1", parent, reply) })
}

func TestLiveEventsResumeAfterListenFails(t *testing.T) {
	old := listenRetry
	listenRetry = time.Millisecond
	t.Cleanup(func() { listenRetry = old })

	live := TS("1700000005.000000")
	calls := 0
	b := &fakeBackend{}
	b.listen = func(ctx context.Context, emit func(Event)) error {
		b.mu.Lock()
		calls++
		n := calls
		b.mu.Unlock()
		if n == 1 {
			return errors.New("dial tcp: network is unreachable")
		}
		emit(Link{State: Connected})
		emit(Posted{Channel: "C1", Msg: Message{TS: live, User: "U1", Text: "after the outage"}})
		<-ctx.Done()
		return nil
	}
	s, _ := startStore(t, b)
	waitFor(t, "a live message after Listen failed once", func() bool { return timelineHas(s, "C1", live) })
	if got := s.Link().State; got != Connected {
		t.Fatalf("link = %v, want Connected", got)
	}
}
