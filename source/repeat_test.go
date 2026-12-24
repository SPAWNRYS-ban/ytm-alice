package main

import (
	"context"
	"testing"
)

func TestRepeatVoicePhrases(t *testing.T) {
	cases := map[string]string{
		"повтор":               "repeat",
		"репит":                "repeat",
		"повтори":              "repeat",
		"Алиса, повтор":        "repeat",
		"Алиса, включи повтор": "repeat-on",
		"включи репит":         "repeat-on",
		"повтори трек":         "repeat",
		"зацикли эту песню":    "repeat-on",
		"выключи повтор":       "repeat-off",
		"отключи репит":        "repeat-off",
		"не повторяй":          "repeat-off",
	}
	for text, want := range cases {
		got, _, ok := voiceAction(text)
		if !ok || got != want {
			t.Fatalf("%q: got %q %v, want %q", text, got, ok, want)
		}
	}
}

func TestRepeatToggles(t *testing.T) {
	t.Setenv("YAM_ROOT", t.TempDir())
	s := &Server{state: State{Queue: []Track{{ID: "vvZpoIJ9n44"}}, Index: 0, Status: "playing"}}
	ctx := context.Background()

	first := s.command(ctx, request{Action: "repeat"})
	if first.Error != "" || first.State == nil || !first.State.Repeat {
		t.Fatalf("first repeat: %+v", first)
	}
	second := s.command(ctx, request{Action: "repeat"})
	if second.Error != "" || second.State == nil || second.State.Repeat {
		t.Fatalf("second repeat: %+v", second)
	}
	on := s.command(ctx, request{Action: "repeat"})
	off := s.command(ctx, request{Action: "repeat-off"})
	if on.Error != "" || on.State == nil || !on.State.Repeat {
		t.Fatalf("repeat on: %+v", on)
	}
	if off.Error != "" || off.State == nil || off.State.Repeat {
		t.Fatalf("repeat-off: %+v", off)
	}
	forced := s.command(ctx, request{Action: "repeat-on"})
	again := s.command(ctx, request{Action: "repeat-on"})
	if forced.Error != "" || forced.State == nil || !forced.State.Repeat {
		t.Fatalf("repeat-on: %+v", forced)
	}
	if again.Error != "" || again.State == nil || !again.State.Repeat {
		t.Fatalf("repeat-on twice must stay enabled: %+v", again)
	}
}

func TestRepeatNeedsTrack(t *testing.T) {
	t.Setenv("YAM_ROOT", t.TempDir())
	s := &Server{}
	res := s.command(context.Background(), request{Action: "repeat"})
	if res.Error == "" {
		t.Fatal("repeat without a queue must fail")
	}
}
