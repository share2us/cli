// SPDX-License-Identifier: GPL-3.0-only
// Copyright (C) 2026 Hassan Khurram

package daemon

import (
	"fmt"
	"testing"
)

// B4: a result notice the window never collects must not keep the session busy.
func TestUncollectedNoticeDoesNotBlockTheSession(t *testing.T) {
	h := newChannelHub()
	h.poll("s1", 123) // the channel was listening
	if !h.notice("s1", ChannelDelivery{RequestID: "sent-1", Prompt: "done"}) {
		t.Fatal("notice not queued for a listening channel")
	}
	// The window stops polling; a task typed into the session later must still get in.
	if h.busyWith("s1") {
		t.Fatal("an uncollected result notice blocked a typed task")
	}
	if _, _, ok := h.deliver("s1", ChannelDelivery{RequestID: "chan-1"}); !ok {
		t.Fatal("an uncollected result notice blocked a channel task")
	}
	// A queued task still occupies it.
	if !h.busyWith("s1") {
		t.Fatal("a typed task could enter beside a queued channel task")
	}
}

func TestUncollectedNoticesAreBounded(t *testing.T) {
	h := newChannelHub()
	h.poll("s1", 123)
	for i := 0; i < 3*maxQueuedNotices; i++ {
		h.notice("s1", ChannelDelivery{RequestID: fmt.Sprintf("r%d", i)})
	}
	h.mu.Lock()
	n := len(h.queue["s1"])
	last := h.queue["s1"][n-1].RequestID
	h.mu.Unlock()
	if n != maxQueuedNotices || last != fmt.Sprintf("r%d", 3*maxQueuedNotices-1) {
		t.Fatalf("queue holds %d notices (last %s), want the newest %d", n, last, maxQueuedNotices)
	}
}
