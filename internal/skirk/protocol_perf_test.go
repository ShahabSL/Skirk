package skirk

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSealOpenWithAEADMatchesLegacy(t *testing.T) {
	key, err := DeriveKey("test-secret-perf")
	if err != nil {
		t.Fatal(err)
	}
	sid, err := ParseSessionID("00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatal(err)
	}
	aead, err := NewEnvelopeAEAD(key)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0x5a, 0x3c}, 1024)
	legacy, err := Seal(key, sid, DirectionUp, 42, payload, false)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := SealWithAEAD(aead, sid, DirectionUp, 42, payload, false)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(legacy, cached) {
		t.Fatal("SealWithAEAD output differs from Seal")
	}
	env1, plain1, err := OpenEnvelope(key, cached)
	if err != nil {
		t.Fatal(err)
	}
	env2, plain2, err := OpenEnvelopeWithAEAD(aead, legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain1, payload) || !bytes.Equal(plain2, payload) || env1.Sequence != env2.Sequence || env1.Direction != env2.Direction {
		t.Fatal("OpenEnvelopeWithAEAD output differs from OpenEnvelope")
	}
	if _, err := SealWithAEAD(nil, sid, DirectionUp, 1, payload, false); err == nil {
		t.Fatal("expected nil AEAD SealWithAEAD error")
	}
	if _, _, err := OpenEnvelopeWithAEAD(nil, cached); err == nil {
		t.Fatal("expected nil AEAD OpenEnvelopeWithAEAD error")
	}
	if _, err := SealWithAEAD(aead, sid, DirectionUp, maxSequence+1, payload, false); err == nil {
		t.Fatal("expected out-of-range sequence error")
	}
}

func TestDriveMuxLaneAEADCacheIsolationAndCap(t *testing.T) {
	mux, err := newDriveMux(&Tunnel{
		Data: NewMemoryStore(), Secret: strings.Repeat("b", 64), SessionID: [16]byte{1, 2, 3, 4},
		ClientID: "client-a", RunID: "run-a", PollInterval: time.Second, Transport: "muxv5",
	}, "exit", DirectionDown, DirectionUp)
	if err != nil {
		t.Fatal(err)
	}
	epochA := strings.Repeat("1", 32)
	epochB := strings.Repeat("2", 32)
	a1, err := mux.laneAEAD("muxv5", DirectionUp, "client-a", "run-a", 0, epochA)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := mux.laneAEAD("muxv5", DirectionUp, "client-a", "run-a", 0, epochA)
	if err != nil {
		t.Fatal(err)
	}
	if a1 != a2 {
		t.Fatal("expected cached AEAD instance on repeated lookup")
	}
	b, err := mux.laneAEAD("muxv5", DirectionUp, "client-a", "run-a", 0, epochB)
	if err != nil {
		t.Fatal(err)
	}
	if a1 == b {
		t.Fatal("distinct epoch must not reuse cached AEAD")
	}
	v4, err := mux.laneAEAD("muxv4", DirectionUp, "client-a", "run-a", 0, epochA)
	if err != nil {
		t.Fatal(err)
	}
	if a1 == v4 {
		t.Fatal("muxv4 and muxv5 must not share cached AEAD")
	}
	// Verify bounded growth at muxLaneAEADCacheLimit.
	for i := 0; i < muxLaneAEADCacheLimit+10; i++ {
		epoch := fmt.Sprintf("%032x", i+1)
		if _, err := mux.laneAEAD("muxv5", DirectionUp, "client-a", "run-a", 1, epoch); err != nil {
			t.Fatal(err)
		}
	}
	mux.laneAEADMu.RLock()
	size := len(mux.laneAEADs)
	mux.laneAEADMu.RUnlock()
	if size > muxLaneAEADCacheLimit {
		t.Fatalf("AEAD cache exceeded limit: got %d want <= %d", size, muxLaneAEADCacheLimit)
	}
}

func TestEncodeDecodeMuxBatchSingleAndMultiFrame(t *testing.T) {
	p1 := bytes.Repeat([]byte("A"), 4096)
	raw1, err := encodeMuxBatch([]muxFrame{{Kind: muxFrameData, StreamID: 7, Seq: 3, Payload: p1}})
	if err != nil {
		t.Fatal(err)
	}
	got1, err := decodeMuxBatch(raw1)
	if err != nil || len(got1) != 1 || !bytes.Equal(got1[0].Payload, p1) {
		t.Fatalf("single frame mismatch: len=%d err=%v", len(got1), err)
	}
	if cap(got1[0].Payload) != len(got1[0].Payload) {
		t.Fatalf("single frame slice cap must be clipped: len=%d cap=%d", len(got1[0].Payload), cap(got1[0].Payload))
	}

	p2 := []byte("second")
	raw2, err := encodeMuxBatch([]muxFrame{
		{Kind: muxFrameData, StreamID: 1, Seq: 1, Payload: p1[:64]},
		{Kind: muxFrameData, StreamID: 1, Seq: 2, Payload: p2},
	})
	if err != nil {
		t.Fatal(err)
	}
	got2, err := decodeMuxBatch(raw2)
	if err != nil || len(got2) != 2 || !bytes.Equal(got2[0].Payload, p1[:64]) || !bytes.Equal(got2[1].Payload, p2) {
		t.Fatalf("multi frame mismatch: len=%d err=%v", len(got2), err)
	}
	// Multi-frame payloads must be copied so modifying raw2 does not mutate them.
	raw2[len(raw2)-1] ^= 0xff
	if !bytes.Equal(got2[1].Payload, p2) {
		t.Fatal("multi-frame payload aliased batch backing buffer")
	}
}

func BenchmarkSeal4MiB(b *testing.B) {
	key, _ := DeriveKey("bench-secret")
	sid := [16]byte{1, 2, 3, 4}
	payload := make([]byte, 4*1024*1024)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Seal(key, sid, DirectionDown, uint64(i+1), payload, false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSealWithAEAD4MiB(b *testing.B) {
	key, _ := DeriveKey("bench-secret")
	aead, _ := NewEnvelopeAEAD(key)
	sid := [16]byte{1, 2, 3, 4}
	payload := make([]byte, 4*1024*1024)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := SealWithAEAD(aead, sid, DirectionDown, uint64(i+1), payload, false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeMuxBatch4MiB(b *testing.B) {
	frames := []muxFrame{{Kind: muxFrameData, StreamID: 1, Seq: 1, Payload: make([]byte, 4*1024*1024)}}
	b.SetBytes(4 * 1024 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := encodeMuxBatch(frames); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeMuxBatchSingle4MiB(b *testing.B) {
	raw, err := encodeMuxBatch([]muxFrame{{Kind: muxFrameData, StreamID: 1, Seq: 1, Payload: make([]byte, 4*1024*1024)}})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(4 * 1024 * 1024)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := decodeMuxBatch(raw); err != nil {
			b.Fatal(err)
		}
	}
}
