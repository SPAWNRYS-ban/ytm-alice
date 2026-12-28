package main

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

// An idle Alice sends nothing for minutes. The event subscription must stay
// one connection instead of being re-dialed after every quiet gap.
func TestVoiceLoopKeepsIdleConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			defer c.Close()
		}
	}()

	old := voiceIPCAddress
	voiceIPCAddress = func() string { return ln.Addr().String() }
	defer func() { voiceIPCAddress = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		(&Server{}).voiceLoop(ctx)
		close(done)
	}()

	time.Sleep(3 * time.Second) // longer than the old 2 s read deadline
	if n := accepted.Load(); n != 1 {
		t.Fatalf("connections to aliced while idle: %d, want 1", n)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("voiceLoop did not stop after cancel")
	}
}

func TestExternalVoiceRouterKeepsDucking(t *testing.T) {
	t.Setenv("YTM_ALICE_VOICE", "0")
	t.Setenv("YTM_ALICE_DATA", t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	old := voiceIPCAddress
	voiceIPCAddress = func() string { return ln.Addr().String() }
	defer func() { voiceIPCAddress = old }()
	in, out := net.Pipe()
	defer in.Close()
	s := &Server{state: State{Status: "playing"}, player: &nativePlayer{in: in, cmd: &exec.Cmd{}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.voiceLoop(ctx) }()
	defer func() {
		cancel()
		out.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("voice subscription did not close")
		}
	}()
	ln.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second))
	conn, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	out.SetDeadline(time.Now().Add(2 * time.Second))
	lines := bufio.NewReader(out)
	for _, tc := range []struct {
		frame  []byte
		volume string
	}{
		{aliceStateFrame(1, "Алиса стоп", "stop-one", true), "volume 0.2\n"},
		{aliceStateFrame(0, "", "", false), "volume 1\n"},
	} {
		if err := frameWrite(conn, tc.frame); err != nil {
			t.Fatal(err)
		}
		if got, err := lines.ReadString('\n'); err != nil || got != tc.volume {
			t.Fatalf("player got %q, want %q: %v", got, tc.volume, err)
		}
	}
	if !s.aliceIdle.Load() || s.snapshot().Status != "playing" {
		t.Fatal("voice command ran or idle event lost")
	}
	conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if n, err := conn.Read(make([]byte, 1)); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("unexpected dialog cancellation or disconnect: %d, %v", n, err)
	}
}
