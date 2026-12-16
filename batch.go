package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nullentropy/clack/chat"
)

type quietRange struct{ min, max time.Duration }

var defaultWindow = quietRange{15 * time.Second, 20 * time.Second}

func parseWindow(s string) (quietRange, error) {
	lo, hi, ranged := strings.Cut(s, "-")
	if !ranged {
		hi = lo
	}
	min, err := time.ParseDuration(lo)
	if err != nil {
		return quietRange{}, fmt.Errorf("window %q: %w", s, err)
	}
	max, err := time.ParseDuration(hi)
	if err != nil {
		return quietRange{}, fmt.Errorf("window %q: %w", s, err)
	}
	if min <= 0 || max < min {
		return quietRange{}, fmt.Errorf("window %q: use a positive range such as 15s-20s", s)
	}
	return quietRange{min, max}, nil
}

type batch struct {
	Channel     string   `json:"channel"`
	ChannelName string   `json:"channel_name"`
	Kind        string   `json:"kind"`
	ThreadTS    chat.TS  `json:"thread_ts,omitempty"`
	Messages    []record `json:"messages"`
}

type convKey struct {
	channel string
	thread  chat.TS
}

type pending struct {
	batch
	due time.Time
	seq int
}

type batcher struct {
	quietRange
	rand func() float64
	open map[convKey]*pending
	seq  int
}

func newBatcher(w quietRange, rand func() float64) *batcher {
	return &batcher{quietRange: w, rand: rand, open: map[convKey]*pending{}}
}

func (b *batcher) add(now time.Time, r record) {
	k := convKey{r.Channel, r.ThreadTS}
	p := b.open[k]
	if p == nil {
		b.seq++
		p = &pending{batch: batch{Channel: r.Channel, ChannelName: r.ChannelName, Kind: r.Kind, ThreadTS: r.ThreadTS}, seq: b.seq}
		b.open[k] = p
	}
	p.Messages = append(p.Messages, r)
	p.due = now.Add(b.min + time.Duration(b.rand()*float64(b.max-b.min)))
}

func (b *batcher) next() (time.Time, bool) {
	var first time.Time
	for _, p := range b.open {
		if first.IsZero() || p.due.Before(first) {
			first = p.due
		}
	}
	return first, !first.IsZero()
}

func (b *batcher) ready(now time.Time) []batch {
	var out []*pending
	for k, p := range b.open {
		if !p.due.After(now) {
			out = append(out, p)
			delete(b.open, k)
		}
	}
	slices.SortFunc(out, func(x, y *pending) int {
		if c := x.due.Compare(y.due); c != 0 {
			return c
		}
		return x.seq - y.seq
	})
	batches := make([]batch, len(out))
	for i, p := range out {
		batches[i] = p.batch
	}
	return batches
}

func (b *batcher) flush() []batch {
	var last time.Time
	for _, p := range b.open {
		if p.due.After(last) {
			last = p.due
		}
	}
	return b.ready(last)
}
