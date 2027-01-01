package skirk

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAdaptiveLimiterWakesImmediatelyOnRelease(t *testing.T) {
	lim := newAdaptiveLimiter(1, 1, directDriveSlowThreshold, "test", nil)
	release1, err := lim.AcquireBytes(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan time.Time, 1)
	go func() {
		rel2, err := lim.AcquireBytes(context.Background(), false)
		if err != nil {
			t.Errorf("AcquireBytes failed: %v", err)
			return
		}
		acquired <- time.Now()
		rel2(nil, 0)
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		lim.mu.Lock()
		waiting := lim.normalWait
		lim.mu.Unlock()
		if waiting == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	releasedAt := time.Now()
	release1(nil, 0)
	select {
	case gotAt := <-acquired:
		if delay := gotAt.Sub(releasedAt); delay > 50*time.Millisecond {
			t.Fatalf("wakeup delay=%s, want prompt wakeup", delay)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter did not wake up after release")
	}
}

func TestAdaptiveLimiterContextCancelNotifiesWaiters(t *testing.T) {
	lim := newAdaptiveLimiter(2, 2, directDriveSlowThreshold, "test", nil)
	lim.reserve = 1
	relPrio, err := lim.AcquireBytes(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer relPrio(nil, 0)
	relNorm, err := lim.AcquireBytes(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer relNorm(nil, 0)

	normalCtx, cancelNormal := context.WithCancel(context.Background())
	normalDone := make(chan error, 1)
	go func() {
		_, err := lim.AcquireBytes(normalCtx, false)
		normalDone <- err
	}()

	var waitCh chan struct{}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		lim.mu.Lock()
		if lim.normalWait == 1 && lim.notify != nil {
			waitCh = lim.notify
			lim.mu.Unlock()
			break
		}
		lim.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	if waitCh == nil {
		t.Fatal("normal waiter did not register on notify channel")
	}

	cancelNormal()
	if err := <-normalDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("normal waiter err=%v, want context.Canceled", err)
	}
	select {
	case <-waitCh:
	default:
		t.Fatal("canceling waiter did not close notify channel to wake blocked priority waiters")
	}
}

func TestMuxLaneEnqueueNormalWakesImmediatelyWhenSpaceFrees(t *testing.T) {
	tunnel := &Tunnel{Data: NewMemoryStore(), PollInterval: time.Second}
	mux, err := newDriveMux(tunnel, "exit", DirectionDown, DirectionUp)
	if err != nil {
		t.Fatal(err)
	}
	lane := mux.lanes[0]
	key := muxStreamKey{ClientID: "c1", RunID: "r1", StreamID: 1}
	for i := 0; i < muxNormalStreamQueue; i++ {
		if err := lane.enqueueNormalFrame(context.Background(), muxFrame{
			Kind: muxFrameData, ClientID: key.ClientID, RunID: key.RunID, StreamID: key.StreamID, Seq: uint64(i + 1), Payload: []byte("x"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan time.Time, 1)
	go func() {
		if err := lane.enqueueNormalFrame(context.Background(), muxFrame{
			Kind: muxFrameData, ClientID: key.ClientID, RunID: key.RunID, StreamID: key.StreamID, Seq: muxNormalStreamQueue + 1, Payload: []byte("y"),
		}); err != nil {
			t.Errorf("enqueueNormalFrame failed: %v", err)
			return
		}
		done <- time.Now()
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		lane.normalMu.Lock()
		waiting := lane.normalSpace != nil
		lane.normalMu.Unlock()
		if waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	freedAt := time.Now()
	if _, ok := lane.takeNormalBatch(context.Background()); !ok {
		t.Fatal("takeNormalBatch returned false")
	}
	select {
	case gotAt := <-done:
		if delay := gotAt.Sub(freedAt); delay > 50*time.Millisecond {
			t.Fatalf("enqueue wakeup delay=%s, want prompt wakeup", delay)
		}
	case <-time.After(time.Second):
		t.Fatal("enqueueNormalFrame did not wake up after space freed")
	}
}

func TestMuxLaneEnqueueNormalWakesImmediatelyOnDrop(t *testing.T) {
	tunnel := &Tunnel{Data: NewMemoryStore(), PollInterval: time.Second}
	mux, err := newDriveMux(tunnel, "exit", DirectionDown, DirectionUp)
	if err != nil {
		t.Fatal(err)
	}
	lane := mux.lanes[0]
	key := muxStreamKey{ClientID: "c1", RunID: "r1", StreamID: 4}
	for i := 0; i < muxNormalStreamQueue; i++ {
		if err := lane.enqueueNormalFrame(context.Background(), muxFrame{
			Kind: muxFrameData, ClientID: key.ClientID, RunID: key.RunID, StreamID: key.StreamID, Seq: uint64(i + 1), Payload: []byte("x"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan time.Time, 1)
	go func() {
		if err := lane.enqueueNormalFrame(context.Background(), muxFrame{
			Kind: muxFrameData, ClientID: key.ClientID, RunID: key.RunID, StreamID: key.StreamID, Seq: muxNormalStreamQueue + 1, Payload: []byte("y"),
		}); err != nil {
			t.Errorf("enqueueNormalFrame failed: %v", err)
			return
		}
		done <- time.Now()
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		lane.normalMu.Lock()
		waiting := lane.normalSpace != nil
		lane.normalMu.Unlock()
		if waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	droppedAt := time.Now()
	mux.dropOutboundNormalFrames(key)
	select {
	case gotAt := <-done:
		if delay := gotAt.Sub(droppedAt); delay > 50*time.Millisecond {
			t.Fatalf("enqueue drop wakeup delay=%s, want prompt wakeup", delay)
		}
	case <-time.After(time.Second):
		t.Fatal("enqueueNormalFrame did not wake up after dropOutboundNormalFrames")
	}
}

func TestMuxLaneEnqueueNormalHonorsCancelWhileWaiting(t *testing.T) {
	tunnel := &Tunnel{Data: NewMemoryStore(), PollInterval: time.Second}
	mux, err := newDriveMux(tunnel, "exit", DirectionDown, DirectionUp)
	if err != nil {
		t.Fatal(err)
	}
	lane := mux.lanes[0]
	key := muxStreamKey{ClientID: "c1", RunID: "r1", StreamID: 3}
	for i := 0; i < muxNormalStreamQueue; i++ {
		if err := lane.enqueueNormalFrame(context.Background(), muxFrame{
			Kind: muxFrameData, ClientID: key.ClientID, RunID: key.RunID, StreamID: key.StreamID, Seq: uint64(i + 1), Payload: []byte("x"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- lane.enqueueNormalFrame(ctx, muxFrame{
			Kind: muxFrameData, ClientID: key.ClientID, RunID: key.RunID, StreamID: key.StreamID, Seq: muxNormalStreamQueue + 1, Payload: []byte("y"),
		})
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		lane.normalMu.Lock()
		waiting := lane.normalSpace != nil
		lane.normalMu.Unlock()
		if waiting {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("enqueueNormalFrame did not return promptly on cancel")
	}
}
