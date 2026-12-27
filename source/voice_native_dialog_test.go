package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"
)

// Exercise the actual length-prefixed Alice IPC loop; local dispatch is
// recorded synchronously at the boundary, never reaching a music service.
func TestVoiceLoopNativeDialogCancellation(t *testing.T) {
	for _, only := range []bool{false, true} {
		for _, text := range []string{"Какая погода", "Включи музыку", "пауза", "следующий трек"} {
			t.Run(fmt.Sprintf("youtube_only=%t/%s", only, text), func(t *testing.T) {
				t.Setenv("YTM_ALICE_DATA", t.TempDir())
				ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				if err := ln.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}
				old := voiceIPCAddress
				voiceIPCAddress = func() string { return ln.Addr().String() }
				defer func() { voiceIPCAddress = old }()
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan struct{})
				settings := defaultSettings()
				settings.YouTubeOnly = only
				s := &Server{settings: &settings, state: State{Status: "playing"}}
				var requests []request
				go func() {
					defer close(done)
					s.voiceLoopWithDispatch(ctx, func(r request, _ string) {
						requests = append(requests, r)
					})
				}()
				defer func() {
					cancel()
					select {
					case <-done:
					case <-time.After(4 * time.Second):
						t.Error("voice loop did not stop")
					}
				}()
				peer, err := ln.AcceptTCP()
				if err != nil {
					t.Fatal(err)
				}
				defer peer.Close()
				if err := peer.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
					t.Fatal(err)
				}

				music := text == "Включи музыку"
				control := text == "пауза" || text == "следующий трек"
				answer := nativeLight
				if music {
					answer = nativeWave
				}
				const id = "12345678-1234-1234-1234-123456789012"
				frames := [][]byte{
					aliceStateFrame(3, text, id, true),
					busyWithResponse(text, id, answer),
					busyWithResponse(text, id, answer), // repeated BUSY, same request
					aliceStateFrame(0, "", "", false),  // processing barrier
				}
				for i, frame := range frames[:len(frames)-1] {
					ev := decodeAlice(frame)
					if _, _, matched := s.voiceAction(normalize(ev.Text)); matched != control || ev.State != 3 || ev.RequestID != id {
						t.Fatalf("frame %d unexpected routing for: %+v", i, ev)
					}
				}
				for _, frame := range frames {
					if err := frameWrite(peer, frame); err != nil {
						t.Fatal(err)
					}
				}
				deadline := time.Now().Add(2 * time.Second)
				for !s.aliceIdle.Load() && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if !s.aliceIdle.Load() {
					t.Fatal("voice loop did not consume all frames")
				}
				cancel()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("voice loop did not stop")
				}
				var cancellations int
				for {
					frame, err := frameRead(peer)
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatalf("read outgoing IPC: %v", err)
					}
					if !bytes.Equal(frame, rpc(8, pi(1, 3))) {
						t.Fatalf("unexpected outgoing IPC frame: %x", frame)
					}
					cancellations++
				}
				want := 0
				if control || (only && music) {
					want = 1
				}
				if cancellations != want || len(requests) != want {
					t.Errorf("CancelRequest frames=%d, dispatches=%d, want %d each", cancellations, len(requests), want)
				}
				if control && len(requests) == 1 && (requests[0].Action != "voice" || requests[0].Query != text) {
					t.Errorf("unexpected control dispatch: %+v", requests[0])
				}
				if music && only && len(requests) == 1 && requests[0].Action != "recommendations" {
					t.Errorf("unexpected takeover: %+v", requests[0])
				}
				if !music && s.state.Status != "playing" {
					t.Errorf("native conversation stopped local player: %s", s.state.Status)
				}
				if music && !only && s.state.Status != "stopped" {
					t.Errorf("native music should stop local player: %s", s.state.Status)
				}
			})
		}
	}
}
