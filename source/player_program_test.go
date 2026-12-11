package main

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
)

// A tiny URL object with the same transform entry point as the YouTube player.
const fixtureURLPlayer = `(function(){
var values;
function URLObject(){this.values={};}
URLObject.prototype.set=function(k,v){this.values[k]=v;};
URLObject.prototype.get=function(k){return this.values[k];};
URLObject.prototype.transform=function(){if(this.values.s!==undefined)this.values.s=this.values.s.split('').reverse().join('');if(this.values.n!==undefined)this.values.n=this.values.n+'-decoded';};
function decipher(base,key,s){var u=new URLObject();u.set('alr','yes');u.set(key,s);return u;}
throwIfNativeStartupRuns();
}).call(this);`

func fixturePlayerVariants() []string {
	return []string{
		fixtureURLPlayer,
		strings.Replace(fixtureURLPlayer, "var values;", "var values=0;values+=1;if(values!==1){throw new Error('compound assignment lost');}", 1),
		strings.Replace(fixtureURLPlayer, "function decipher(base,key,s)", "var decipher=function(base,key,s)", 1),
		strings.Replace(fixtureURLPlayer, "function decipher(base,key,s)", "decipher=function(base,key,s)", 1),
		"var ignored={};" + strings.Replace(fixtureURLPlayer, "}).call(this);", "})();", 1),
		strings.Replace(fixtureURLPlayer, "throwIfNativeStartupRuns();", "if(false){missing();}else if(false){missing();}(throwIfNativeStartupRuns());", 1),
	}
}

func TestPlayerPreprocessingKeepsTransformsWithoutNativeStartup(t *testing.T) {
	for _, player := range fixturePlayerVariants() {
		code, err := preprocessPlayer(player)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(code, "throwIfNativeStartupRuns") || !strings.Contains(code, "_result.sig") || !strings.Contains(code, "_result.n") {
			t.Fatal("startup or missing transforms")
		}
	}
}

func TestPlayerPreprocessingRejectsUnknownStructure(t *testing.T) {
	for _, player := range []string{"", "invalid syntax{", "(function(){var x=1;}).call(this);", "callNativeStartup();"} {
		if _, err := preprocessPlayer(player); err == nil {
			t.Fatal("accepted unknown player")
		}
	}
}

// The URL object of the miniature players below: `transform` reverses what was set.
const fixturePoolURLClass = `g.Lm=class{constructor(a){this.a=a}set(k,v){this[k]=v}get(k){return this[k]}transform(){if(this.n!==void 0)this.n=this.n.split('').reverse().join('');if(this.s!==void 0)this.s=this.s.split('').reverse().join('')}};`

// A string pool with "set" at 4, "alr" at 1 and "yes" at 2.
const fixturePoolSplit = `g.d='x}alr}yes}q}set}transform'.split('}');`

// fixturePoolPlayer wraps the body of a miniature player.
func fixturePoolPlayer(body string) string {
	return "var _yt_player={};(function(g){var window=this;'use strict';" + body + "})(_yt_player);"
}

// Players after the `_tcl` variant of b6fad11a, where `set("alr","yes")` is hidden behind
// the pool: `a[g.d[e ^ 9]](g.d[e ^ 12], g.d[e ^ 15])` matches it when e is 13. The last
// one needs a call that installs a prototype, which the 0.8.0 preprocessing dropped.
// `kept` are fragments of the generated program; yt-dlp/ejs 0.9.0 generates the same
// solvers and gets the same results for these players.
var fixturePoolPlayers = []struct {
	name, player string
	kept         []string
}{
	{"split pool, computed index", fixturePoolPlayer(fixturePoolSplit + "g.B=[];" + fixturePoolURLClass +
		"var dec=function(a,b=g.d[0],c=g.d[0]){var e=g.B[1]%97;a=new g.Lm(a,!0);a[g.d[e^9]](g.d[e^12],g.d[e^15]);if(c!==void 0)a.set('s',c);return a};startupMustNotRun();"),
		[]string{"g.B[1] = 13;", "const url = (dec)("}},
	{"array pool, plain index", fixturePoolPlayer("g.d=['x','alr','yes','q','set','transform'" + strings.Repeat(",'p'", 495) + "];g.B=[];" + fixturePoolURLClass +
		"g.dec=function(a,b,c){var u=new g.Lm(a,!0);u[g.d[4]](g.d[1],g.d[2]);if(c!==void 0)u.set(b,c);return u};"),
		[]string{"const url = (g.dec)("}},
	{"split pool, index from a call", fixturePoolPlayer(fixturePoolSplit + "g.B=[];" + fixturePoolURLClass +
		"var dec=function(k,off,a,b,c){var e=(k^off)%97;var u=new g.Lm(a,!0);u[g.d[e^9]](g.d[e^12],g.d[e^15]);if(c!==void 0)u.set(b,c);return u};var earlier=function(u,s){return dec(1,2,u,'s',s)};var later=function(u,s){return (0,dec)(5,8,u,'s',s)};startupMustNotRun();"),
		[]string{"const url = (dec)(5, 8, "}},
	{"prototype installed by a call", fixturePoolPlayer(
		"var install,Url;install=function(a){a.prototype={set:function(k,v){this[k]=v},get:function(k){return this[k]},transform:function(){if(this.n!==void 0)this.n=this.n.split('').reverse().join('');if(this.s!==void 0)this.s=this.s.split('').reverse().join('')}}};Url=function(a){this.a=a};install(Url);startupMustNotRun();function decipher(base,key,s){var u=new Url();u.set('alr','yes');u.set(key,s);return u;}"),
		[]string{"install(Url);", "const url = (decipher)("}},
}

func TestPlayerPreprocessingSolvesPoolPlayers(t *testing.T) {
	for _, test := range fixturePoolPlayers {
		code, err := preprocessPlayer(test.player)
		if err != nil {
			t.Fatal(test.name, err)
		}
		for _, fragment := range test.kept {
			if !strings.Contains(code, fragment) {
				t.Errorf("%s: %q missing from the generated program", test.name, fragment)
			}
		}
		if strings.Contains(code, "startupMustNotRun") {
			t.Errorf("%s: a startup call reached the generated program", test.name)
		}
	}
}

// fixtureTclPlayer returns the real `player_embed_es6_tcl…/base.js` when a
// local copy is provided in YTM_ALICE_TEST_PLAYER_TCL. The player's code is
// not stored in this repository. The expectations below are for release
// b6fad11a; its address is the `base.js` path listed on the embed page of any
// video.
func fixtureTclPlayer(t *testing.T) string {
	t.Helper()
	path := os.Getenv("YTM_ALICE_TEST_PLAYER_TCL")
	if path == "" {
		t.Skip("set YTM_ALICE_TEST_PLAYER_TCL to a local copy of a tcl player")
	}
	player, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(player)
}

func TestPlayerPreprocessingSolvesTclPlayer(t *testing.T) {
	code, err := preprocessPlayer(fixtureTclPlayer(t))
	if err != nil {
		t.Fatal(err)
	}
	// `bJ` reads the pool with e = g.B[17] % 76201; yt-dlp/ejs 0.9.0 sets the slot the same way.
	for _, fragment := range []string{"g.B[17] = 2582;", "const url = (bJ)("} {
		if !strings.Contains(code, fragment) {
			t.Errorf("%q missing from the generated program", fragment)
		}
	}
}

func TestNativePreprocessedSignatureAndNChallenges(t *testing.T) {
	if os.Getenv("YTM_ALICE_RESOLVER") == "" {
		t.Skip("native resolver not available")
	}
	for _, player := range fixturePlayerVariants() {
		code, err := preprocessPlayer(player)
		if err != nil {
			t.Fatal(err)
		}
		result, err := runDecipher(context.Background(), map[string]any{"type": "preprocessed", "preprocessed_player": code, "requests": []any{
			map[string]any{"type": "sig", "challenges": []string{"abcdef"}},
			map[string]any{"type": "n", "challenges": []string{"12345"}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if str(get(result, "responses", 0, "data", "abcdef")) != "fedcba" || str(get(result, "responses", 1, "data", "12345")) != "12345-decoded" {
			t.Fatal("incorrect challenge transformation")
		}
	}
}

// assertNativeChallenges solves challenges through the native helper and compares
// with yt-dlp/ejs 0.9.0.
func assertNativeChallenges(t *testing.T, name, player string, sig, n map[string]string) {
	t.Helper()
	code, err := preprocessPlayer(player)
	if err != nil {
		t.Fatal(name, err)
	}
	result, err := runDecipher(context.Background(), map[string]any{"type": "preprocessed", "preprocessed_player": code, "requests": []any{
		map[string]any{"type": "sig", "challenges": slices.Sorted(maps.Keys(sig))},
		map[string]any{"type": "n", "challenges": slices.Sorted(maps.Keys(n))},
	}})
	if err != nil {
		t.Fatal(name, err)
	}
	for i, kind := range []map[string]string{sig, n} {
		for challenge, expected := range kind {
			if got := str(get(result, "responses", i, "data", challenge)); got != expected {
				t.Errorf("%s: %q became %q (%v), want %q", name, challenge, got, str(get(result, "responses", i, "error")), expected)
			}
		}
	}
}

func TestNativePreprocessedPoolPlayers(t *testing.T) {
	if os.Getenv("YTM_ALICE_RESOLVER") == "" {
		t.Skip("native resolver not available")
	}
	reversed := map[string]string{"abcdef": "fedcba", "0aS3dF5gH8jK2lQ": "Ql2Kj8Hg5Fd3Sa0", "rYKKd90cGmViBQaX": "XaQBiVmGc09dKKYr", "12345": "54321"}
	for _, test := range fixturePoolPlayers {
		assertNativeChallenges(t, test.name, test.player, reversed, reversed)
	}
	assertNativeChallenges(t, "player b6fad11a", fixtureTclPlayer(t),
		map[string]string{
			"2Qv3tY7uI9oP2wEr5tY6M4jAF": "2Qv3tY7uI9oP2wEr5tY6M4",
			"AOq0QJ8wRQIgVUnjBZ0mZqkFJghDXD6aHbFcLyYdZk2kCIQD6kLmN0pQ3rStUvWxYz4AaBbCcDdEeFfGgHhIiJjKkLl": "AOq0QJ8wRQIgVUnjBZ0mZqkFJghDXD6aHbFcLyYdZk2kCIQD6kLmN0pQ3rStUvWxYz4AaBbCcDdEeFfGgHhIiJjK",
		},
		map[string]string{
			"rYKKd90cGmViBQaX":       "ZZf_LS_yxj4byn",
			"6M4jAF2Q9oR7wXzLb3KcDe": "T7OtVldqte7ldTYojtTo",
			"9Pq_L4r-Mn2oK7iJ6hU":    "yknbV21HTYsbD4XDi",
		})
}

// assertNativePublicStream resolves a public stream whose player `script` serves `player`.
func assertNativePublicStream(t *testing.T, script, player, n, decoded string) {
	t.Helper()
	c := newCatalog()
	response := map[string]any{"playabilityStatus": map[string]any{"status": "OK"}, "streamingData": map[string]any{"adaptiveFormats": []any{map[string]any{"itag": 140, "url": "https://test.googlevideo.com/audio?n=" + n, "mimeType": "audio/mp4", "audioChannels": 2, "contentLength": "1024"}}}}
	raw, _ := json.Marshal(response)
	c.http = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "music.youtube.com" {
			t.Fatal("public metadata unexpectedly required a session")
		}
		var content string
		switch {
		case strings.HasPrefix(r.URL.Path, "/embed/"):
			content = `<script src="` + script + `"></script>`
		case strings.HasPrefix(r.URL.Path, "/s/player/"):
			content = player
		case r.URL.Path == "/watch":
			content = "var ytInitialPlayerResponse=" + string(raw) + ";"
		default:
			content = string(raw)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(content))}, nil
	})}
	stream, err := c.resolve(context.Background(), "abcdefghijk")
	if err != nil {
		t.Fatal(err)
	}
	link, err := url.Parse(stream.url)
	if err != nil || link.Query().Get("n") != decoded {
		t.Fatal("public n challenge bypassed current decoder")
	}
}

func TestNativePublicStreamUsesModernNTransform(t *testing.T) {
	if os.Getenv("YTM_ALICE_RESOLVER") == "" {
		t.Skip("native resolver not available")
	}
	assertNativePublicStream(t, "/s/player/test/player_ias.vflset/en_US/base.js", fixtureURLPlayer, "12345", "12345-decoded")
}

func TestNativePublicStreamUsesTclPlayer(t *testing.T) {
	if os.Getenv("YTM_ALICE_RESOLVER") == "" {
		t.Skip("native resolver not available")
	}
	assertNativePublicStream(t, "/s/player/b6fad11a/player_embed_es6_tcl.vflset/en_US/base.js", fixtureTclPlayer(t), "rYKKd90cGmViBQaX", "ZZf_LS_yxj4byn")
}
