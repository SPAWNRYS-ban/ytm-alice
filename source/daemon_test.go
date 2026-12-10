package main

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

func TestDaemonLockExclusive(t *testing.T) {
	dir := t.TempDir()
	first, err := lockDaemon(dir, "supervisor.lock", false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := lockDaemon(dir, "supervisor.lock", true)
	if second != nil {
		second.Close()
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("concurrent lock returned %v, want EWOULDBLOCK", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err = lockDaemon(dir, "supervisor.lock", true)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
}

func TestSupervisorBackoffCapsAtOneMinute(t *testing.T) {
	delay := initialSupervisorDelay
	for _, seconds := range []int{2, 4, 8, 16, 32, 60, 60} {
		if want := time.Duration(seconds) * time.Second; delay != want {
			t.Fatalf("delay is %v, want %v", delay, want)
		}
		delay = nextSupervisorDelay(delay)
	}
}
