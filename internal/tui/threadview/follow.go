package threadview

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
)

// retryAfter is how long a dropped stream waits before it is opened again.
const retryAfter = 2 * time.Second

// follower owns the goroutine that streams one session's thread. cancel ends
// it; done closes once it has ended.
type follower struct {
	parent string
	cancel context.CancelFunc
	pages  chan pageMsg
	done   chan struct{}
}

// startFollowing streams parent's thread from cursor, opening the stream again
// from where it got to whenever it drops.
func startFollowing(api API, parent, cursor string) *follower {
	ctx, cancel := context.WithCancel(context.Background())
	f := &follower{parent: parent, cancel: cancel, pages: make(chan pageMsg), done: make(chan struct{})}
	go f.run(ctx, api, cursor)
	return f
}

func (f *follower) run(ctx context.Context, api API, cursor string) {
	defer close(f.done)
	defer close(f.pages)
	for ctx.Err() == nil {
		err := api.FollowThread(ctx, f.parent, cursor, func(page v1.SessionThread) error {
			cursor = page.Next
			return f.send(ctx, pageMsg{from: f, page: page})
		})
		if err != nil && f.send(ctx, pageMsg{from: f, err: err}) != nil {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(retryAfter):
		}
	}
}

// send hands msg to the program, unless the stream was dropped first.
func (f *follower) send(ctx context.Context, msg pageMsg) error {
	if ctx.Err() == nil {
		select {
		case f.pages <- msg:
			return nil
		case <-ctx.Done():
		}
	}
	return fmt.Errorf("the stream was dropped: %w", ctx.Err())
}

// next waits for the stream's next page.
func (f *follower) next() tea.Cmd {
	return func() tea.Msg {
		if msg, ok := <-f.pages; ok {
			return msg
		}
		return nil
	}
}
