package livechat_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	livechat "github.com/KevinGong2013/feishu-livechat"
)

func TestOnUserMessageFiresUnlessPaused(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var got []livechat.UserMessageEvent
	var err error
	e.bridge, err = livechat.New(livechat.Config{
		Store:   e.store,
		Blobs:   e.blobs,
		Backend: e.backend,
		OnUserMessage: func(_ context.Context, ev livechat.UserMessageEvent) {
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := e.bridge.SendText(ctx, alice, "hello"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 1
	})
	mu.Lock()
	if got[0].User.ID != "alice" || got[0].Message.Blocks[0].Text != "hello" || got[0].Conversation.AIPaused {
		t.Fatalf("event: %+v", got[0])
	}
	mu.Unlock()

	if err := e.bridge.SetAIPaused(ctx, e.conv(t, "alice").ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.bridge.SendText(ctx, alice, "again"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("paused conversation still fired OnUserMessage: %d", len(got))
	}
}

func TestOnUserMessageImage(t *testing.T) {
	e := newEnv(t)
	fired := make(chan livechat.UserMessageEvent, 1)
	bridge, err := livechat.New(livechat.Config{
		Store:   e.store,
		Blobs:   e.blobs,
		Backend: e.backend,
		OnUserMessage: func(_ context.Context, ev livechat.UserMessageEvent) {
			fired <- ev
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bridge.SendImage(context.Background(), alice, pngBytes(t, 4, 4)); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-fired:
		if ev.Message.Blocks[0].Type != livechat.BlockImage {
			t.Fatalf("want image event, got %+v", ev.Message)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnUserMessage not fired for image")
	}
}

func TestHumanReplyPausesAI(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.bridge.SendText(ctx, alice, "help"); err != nil {
		t.Fatal(err)
	}
	if e.conv(t, "alice").AIPaused {
		t.Fatal("AI should start unpaused")
	}
	e.agent(t, "om_human", "我来")
	if !e.conv(t, "alice").AIPaused {
		t.Fatal("human @bot reply must set ai_paused")
	}
	if _, err := e.bridge.SendAgentText(ctx, e.conv(t, "alice").ID, "AI 还想回"); !errors.Is(err, livechat.ErrAIPaused) {
		t.Fatalf("SendAgentText while paused: %v", err)
	}
}

func TestSendAgentTextStoresBroadcastsAndPostsCard(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.bridge.SendText(ctx, alice, "订单呢"); err != nil {
		t.Fatal(err)
	}
	ch, cancel := e.bridge.Subscribe("alice")
	defer cancel()

	conv := e.conv(t, "alice")
	m, err := e.bridge.SendAgentText(ctx, conv.ID, "已经发货")
	if err != nil {
		t.Fatal(err)
	}
	if m.Sender != livechat.SenderAgent || m.AgentID != livechat.AIAgentID || m.Status != livechat.StatusSent || m.RemoteID == "" {
		t.Fatalf("AI message: %+v", m)
	}
	posts := e.backend.postsIn(conv.RootMessageID)
	if len(posts) < 2 || posts[len(posts)-1] != "[ai] 已经发货" {
		t.Fatalf("AI card not posted: %v", posts)
	}

	deadline := time.After(2 * time.Second)
	var sawSent bool
	for !sawSent {
		select {
		case got := <-ch:
			if got.ID == m.ID && got.Status == livechat.StatusSent && got.RemoteID == m.RemoteID {
				sawSent = true
			}
		case <-deadline:
			t.Fatal("AI reply not pushed on the hub")
		}
	}

	stored, err := e.store.MessageByRemoteID(ctx, m.RemoteID)
	if err != nil || stored.ID != m.ID {
		t.Fatalf("remote_id not stored: %+v %v", stored, err)
	}
}

func TestCardActionRecallAndToggle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.bridge.SendText(ctx, alice, "hi"); err != nil {
		t.Fatal(err)
	}
	m, err := e.bridge.SendAgentText(ctx, e.conv(t, "alice").ID, "自动回复内容")
	if err != nil {
		t.Fatal(err)
	}

	res, err := e.bridge.HandleCardAction(ctx, livechat.CardAction{
		RemoteID:       m.RemoteID,
		Action:         livechat.CardActionToggleAI,
		ConversationID: m.ConversationID,
	})
	if err != nil || !res.AIPaused || res.Text != "自动回复内容" {
		t.Fatalf("pause: %+v %v", res, err)
	}
	if !e.conv(t, "alice").AIPaused {
		t.Fatal("toggle must pause")
	}
	res, err = e.bridge.HandleCardAction(ctx, livechat.CardAction{
		RemoteID: m.RemoteID,
		Action:   livechat.CardActionToggleAI,
	})
	if err != nil || res.AIPaused {
		t.Fatalf("resume: %+v %v", res, err)
	}

	ch, cancel := e.bridge.Subscribe("alice")
	defer cancel()
	res, err = e.bridge.HandleCardAction(ctx, livechat.CardAction{
		RemoteID: m.RemoteID,
		Action:   livechat.CardActionRecall,
	})
	if err != nil || !res.Recalled {
		t.Fatalf("recall: %+v %v", res, err)
	}
	select {
	case got := <-ch:
		if got.ID != m.ID || !got.Recalled {
			t.Fatalf("recall push: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("recall not pushed")
	}
}
