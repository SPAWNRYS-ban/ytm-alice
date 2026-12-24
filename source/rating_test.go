package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A 403 on one authenticated call (rating, browse) must not be mistaken for an
// expired session: doing so locked likes and playlists out until re-login.
func TestForbiddenRatingDoesNotExpireSession(t *testing.T) {
	c := newCatalog()
	c.auth = &Credentials{Cookie: "SAPISID=fixture-only", AuthUser: "0"}
	c.playerSTS = 20761
	c.http.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	err := c.rate(context.Background(), "abcdefghijk", "like")
	if err == nil {
		t.Fatal("403 reported success")
	}
	if errors.Is(err, errSessionExpired) {
		t.Fatal("403 was reported as an expired session")
	}
	if status := c.authStatus(); status.Expired || !status.Configured {
		t.Fatalf("403 changed the auth status: %+v", status)
	}
}

func TestRatingEndpoints(t *testing.T) {
	cases := map[string]string{
		"like":      "like/like",
		"dislike":   "like/dislike",
		"unlike":    "like/removelike",
		"undislike": "like/removelike",
		"unrate":    "like/removelike",
	}
	for action, want := range cases {
		got, ok := ratingEndpoint(action)
		if !ok || got != want {
			t.Fatalf("%s: got %q %v, want %q", action, got, ok, want)
		}
	}
	if _, ok := ratingEndpoint("play"); ok {
		t.Fatal("play is not a rating")
	}
}

func likeButton(status string) map[string]any {
	return map[string]any{"button": map[string]any{"likeButtonRenderer": map[string]any{"likeStatus": status}}}
}

func TestParseLikeStatus(t *testing.T) {
	cases := []struct {
		name string
		root map[string]any
		want string
		ok   bool
	}{
		{
			name: "like",
			root: map[string]any{"transportControls": map[string]any{"transportControlsRenderer": map[string]any{"buttons": []any{likeButton("LIKE")}}}},
			want: "like", ok: true,
		},
		{
			name: "dislike",
			root: map[string]any{"transportControls": map[string]any{"transportControlsRenderer": map[string]any{"buttons": []any{likeButton("DISLIKE")}}}},
			want: "dislike", ok: true,
		},
		{
			name: "neutral",
			root: map[string]any{"transportControls": map[string]any{"transportControlsRenderer": map[string]any{"buttons": []any{likeButton("INDIFFERENT")}}}},
			want: "", ok: true,
		},
		{
			name: "entity fallback",
			root: map[string]any{"frameworkUpdates": map[string]any{"entityBatchUpdate": map[string]any{"mutations": []any{map[string]any{"payload": map[string]any{"likeStatusEntity": map[string]any{"likeStatus": "LIKE"}}}}}}},
			want: "like", ok: true,
		},
		{
			name: "player controls win over recommendations",
			root: map[string]any{
				"transportControls": map[string]any{"transportControlsRenderer": map[string]any{"buttons": []any{likeButton("LIKE")}}},
				"frameworkUpdates":  map[string]any{"likeStatusEntity": map[string]any{"likeStatus": "DISLIKE"}},
			},
			want: "like", ok: true,
		},
		{
			name: "missing",
			root: map[string]any{"contents": map[string]any{}},
			want: "", ok: false,
		},
	}
	for _, tc := range cases {
		got, ok := parseLikeStatus(tc.root)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("%s: got (%q,%v), want (%q,%v)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSetRatingLockedMarksKnown(t *testing.T) {
	s := &Server{ratings: map[string]string{}, ratingChecked: map[string]bool{}, ratingRetry: map[string]time.Time{"track": time.Now().Add(time.Hour)}, ratingFetching: map[string]bool{"track": true}}
	s.setRatingLocked("track", "like")
	if s.ratings["track"] != "like" || !s.ratingChecked["track"] {
		t.Fatalf("rating not stored: %#v", s.ratings)
	}
	if _, ok := s.ratingRetry["track"]; ok {
		t.Fatal("retry was not cleared")
	}
	if s.ratingFetching["track"] {
		t.Fatal("fetch marker was not cleared")
	}
	s.setRatingLocked("track", "")
	if _, ok := s.ratings["track"]; ok {
		t.Fatal("neutral rating was not removed")
	}
}

func TestRatingValue(t *testing.T) {
	cases := map[string]string{"like": "like", "dislike": "dislike", "unlike": "", "undislike": "", "unrate": ""}
	for action, want := range cases {
		if got := ratingValue(action); got != want {
			t.Fatalf("%s: got %q, want %q", action, got, want)
		}
	}
}

func TestSnapshotShowsCurrentRating(t *testing.T) {
	s := &Server{state: State{Queue: []Track{{ID: "first"}, {ID: "second"}}, Index: 1}, ratings: map[string]string{"first": "dislike", "second": "like"}}
	if got := s.snapshot().Rating; got != "like" {
		t.Fatalf("rating: got %q, want like", got)
	}
	s.state.Index = 0
	if got := s.snapshot().Rating; got != "dislike" {
		t.Fatalf("rating after track change: got %q, want dislike", got)
	}
}

func TestRatingVoicePhrases(t *testing.T) {
	cases := map[string]string{
		"лайк":                        "like",
		"Алиса, поставь лайк":         "like",
		"поставь лайк этому треку":    "like",
		"мне нравится этот трек":      "like",
		"дизлайк":                     "dislike",
		"Алиса, поставь дизлайк":      "dislike",
		"мне не нравится эта песня":   "dislike",
		"убери лайк":                  "unlike",
		"сними лайк с трека":          "unlike",
		"убери дизлайк":               "undislike",
		"сними дизлайк с этого трека": "undislike",
		"убери оценку":                "unrate",
		"включи мои лайки":            "play",
		"включи на ютубе Linkin Park": "play",
		"перемотай на 25 секунду":     "seek",
	}
	for text, want := range cases {
		got, _, ok := voiceAction(text)
		if !ok || got != want {
			t.Fatalf("%q: got %q %v, want %q", text, got, ok, want)
		}
	}
}
