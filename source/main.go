package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const version = "0.7.8"
const relayAddr = "127.0.0.1:18883"

func dataDir() string {
	if s := os.Getenv("YTM_ALICE_DATA"); s != "" {
		return s
	}
	if s := os.Getenv("YAM_VAR"); s != "" {
		return filepath.Join(s, "local.ytm-alice")
	}
	root := os.Getenv("YAM_ROOT")
	if root == "" {
		root = "/data/yam"
	}
	return filepath.Join(root, "var", "local.ytm-alice")
}
func runDir() string     { return "/tmp/ytm-alice-run" }
func socketPath() string { return filepath.Join(runDir(), "control.sock") }

type State struct {
	Version     string      `json:"version"`
	Status      string      `json:"status"`
	Queue       []Track     `json:"queue"`
	Index       int         `json:"index"`
	PositionMS  int64       `json:"position_ms"`
	Error       string      `json:"error,omitempty"`
	Announce    bool        `json:"announce"`
	LoggedIn    bool        `json:"logged_in"`
	NativeMedia bool        `json:"native_media"`
	Radio       bool        `json:"radio"`
	Shuffle     bool        `json:"shuffle"`
	Repeat      bool        `json:"repeat"`
	Rating      string      `json:"rating,omitempty"`
	Auth        *AuthStatus `json:"auth,omitempty"`
}
type request struct {
	Action string `json:"action"`
	Query  string `json:"query,omitempty"`
	Single bool   `json:"single,omitempty"` // play: queue only the best match
	// play fallbacks when Query finds nothing: the catalog song by its title,
	// then the spoken request.
	Title  string `json:"title,omitempty"`
	Artist string `json:"artist,omitempty"`
	Spoken string `json:"spoken,omitempty"`
	// SpokenFirst: the catalog song does not match the spoken words.
	SpokenFirst bool           `json:"spoken_first,omitempty"`
	Index       int            `json:"index,omitempty"`
	PositionMS  int64          `json:"position_ms,omitempty"`
	Auth        *Credentials   `json:"auth,omitempty"`
	Settings    *SettingsPatch `json:"settings,omitempty"`
}
type response struct {
	State      *State           `json:"state,omitempty"`
	Tracks     []Track          `json:"tracks,omitempty"`
	Error      string           `json:"error,omitempty"`
	Auth       *AuthStatus      `json:"auth,omitempty"`
	Playlists  []Playlist       `json:"playlists,omitempty"`
	Accounts   []YouTubeAccount `json:"accounts,omitempty"`
	TVLogin    *TVLoginState    `json:"tv_login,omitempty"`
	Settings   *Settings        `json:"settings,omitempty"`
	WebAddr    string           `json:"web_addr,omitempty"`
	LEDControl bool             `json:"led_control"`
}
type nativePlayer struct {
	cmd     *exec.Cmd
	in      io.WriteCloser
	mu      sync.Mutex
	token   string
	source  streamInfo
	attempt int
	window  *seekWindow // set when playback starts mid-track
}

func (p *nativePlayer) send(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.in != nil {
		fmt.Fprintln(p.in, line)
	}
}
func (p *nativePlayer) stop() {
	p.send("stop")
	if p.in != nil {
		p.in.Close()
	}
	time.AfterFunc(2*time.Second, func() {
		if p.cmd.Process != nil {
			p.cmd.Process.Kill()
		}
	})
}

type Server struct {
	mu               sync.Mutex
	state            State
	catalog          *Catalog
	player           *nativePlayer
	generation       uint64
	lookupGeneration uint64
	prepCancel       context.CancelFunc
	latestSearch     []Track
	speechMu         sync.Mutex
	closing          bool
	mediaConnected   atomic.Bool
	settings         *Settings
	webAddr          string
	queueOrder       []Track
	queueCast        bool
	ratings          map[string]string
	ratingChecked    map[string]bool
	ratingFetching   map[string]bool
	ratingRetry      map[string]time.Time
	ratingEpoch      uint64
	radioLoad        *radioLoad
	aliceIdle        atomic.Bool
}

func (s *Server) snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.state
	options := s.settingsLocked()
	v.Radio, v.Shuffle = options.Radio, options.Shuffle
	v.Queue = append([]Track(nil), v.Queue...)
	for i := range v.Queue {
		if v.Queue[i].ThumbnailURL == "" {
			v.Queue[i].ThumbnailURL = fallbackThumbnail(v.Queue[i].ID)
		}
	}
	v.LoggedIn = s.catalog != nil && s.catalog.credentials() != nil
	v.NativeMedia = s.mediaConnected.Load()
	v.Rating = ""
	if len(v.Queue) > 0 && v.Index >= 0 && v.Index < len(v.Queue) {
		v.Rating = s.ratings[v.Queue[v.Index].ID]
	}
	if s.catalog != nil {
		status := s.catalog.authStatus()
		v.Auth = &status
	}
	return v
}
func (s *Server) saveLocked() {
	raw, _ := json.Marshal(s.state)
	path := filepath.Join(dataDir(), "state.json")
	if err := os.WriteFile(path+".tmp", raw, 0600); err == nil {
		os.Rename(path+".tmp", path)
	}
}
func (s *Server) stopLocked() {
	s.generation++
	if s.prepCancel != nil {
		s.prepCancel()
		s.prepCancel = nil
	}
	if s.player != nil {
		s.player.stop()
		s.player = nil
	}
}
func (s *Server) command(ctx context.Context, r request) response {
	switch r.Action {
	case "config-get", "config-set":
		return s.settingsCommand(r)
	case "shuffle-on", "shuffle-off":
		return s.shuffleQueue(r.Action == "shuffle-on")
	case "auth-status", "auth-check", "auth-import", "auth-logout", "auth-discover", "auth-accounts", "auth-select", "auth-tv-start", "auth-tv-status", "auth-tv-cancel":
		return s.authCommand(ctx, r)
	case "playlists":
		playlists, err := s.catalog.library(ctx)
		if err != nil {
			return s.catalogError(err)
		}
		return response{Playlists: playlists}
	case "playlist":
		if err := s.catalog.requireAuth(ctx); err != nil {
			return s.catalogError(err)
		}
		if !playlistID.MatchString(r.Query) {
			return response{Error: "нужен ID плейлиста из команды playlists"}
		}
		return s.command(ctx, request{Action: "play", Query: "https://music.youtube.com/playlist?list=" + r.Query})
	case "status", "queue":
		v := s.snapshot()
		return response{State: &v}
	case "like", "dislike", "unlike", "undislike", "unrate":
		s.mu.Lock()
		if len(s.state.Queue) == 0 || s.state.Index < 0 || s.state.Index >= len(s.state.Queue) {
			s.mu.Unlock()
			return response{Error: "сейчас ничего не играет"}
		}
		id := s.state.Queue[s.state.Index].ID
		s.mu.Unlock()
		if err := s.catalog.rate(ctx, id, r.Action); err != nil {
			return s.catalogError(err)
		}
		s.mu.Lock()
		s.setRatingLocked(id, ratingValue(r.Action))
		s.mu.Unlock()
		log.Printf("rating %s track=%s", r.Action, id)
		v := s.snapshot()
		return response{State: &v}
	case "repeat", "repeat-on", "repeat-off":
		s.mu.Lock()
		if len(s.state.Queue) == 0 || s.state.Index < 0 || s.state.Index >= len(s.state.Queue) {
			s.mu.Unlock()
			return response{Error: "сейчас ничего не играет"}
		}
		switch r.Action {
		case "repeat-off":
			s.state.Repeat = false
		case "repeat-on":
			s.state.Repeat = true
		default:
			s.state.Repeat = !s.state.Repeat
		}
		enabled := s.state.Repeat
		s.saveLocked()
		s.mu.Unlock()
		log.Printf("repeat %v", enabled)
		v := s.snapshot()
		return response{State: &v}
	case "search", "liked":
		epoch := s.catalog.authEpoch.Load()
		query := r.Query
		if r.Action == "liked" {
			query = "мои лайки"
		}
		t, e := s.catalog.lookup(ctx, query)
		if e != nil {
			if r.Action == "liked" && errors.Is(e, errNoTracks) {
				return response{Tracks: []Track{}}
			}
			return s.catalogError(e)
		}
		s.mu.Lock()
		if epoch != s.catalog.authEpoch.Load() {
			s.mu.Unlock()
			return response{Error: "аккаунт изменился; повторите поиск"}
		}
		s.latestSearch = append([]Track(nil), t...)
		s.mu.Unlock()
		return response{Tracks: t}
	case "play", "recommendations":
		s.mu.Lock()
		// Resolve before stopping: an irrelevant/missing result must not
		// interrupt the song already playing (#14).
		s.lookupGeneration++
		lookup := s.lookupGeneration
		g := s.generation
		s.mu.Unlock()
		var tracks []Track
		var e error
		if r.Action == "recommendations" {
			tracks, e = s.catalog.recommendations(ctx)
			// A personal mix lists songs twice like radio does (audio and
			// clip under different IDs).
			tracks = newRadioTracks(nil, tracks)
		} else {
			step := "spoken first"
			e = errNoTracks
			if r.SpokenFirst {
				tracks, e = s.catalog.playLookup(ctx, r.Spoken)
			}
			if errors.Is(e, errNoTracks) {
				step = "query"
				tracks, e = s.catalog.playLookup(ctx, r.Query)
			}
			if errors.Is(e, errNoTracks) && r.Title != "" {
				if found, err := s.catalog.titleLookup(ctx, r.Artist, r.Title); err == nil {
					step, tracks, e = "title", found, nil
				}
			}
			if errors.Is(e, errNoTracks) && r.Spoken != "" && r.Spoken != r.Query && !r.SpokenFirst {
				if found, err := s.catalog.playLookup(ctx, r.Spoken); err == nil {
					step, tracks, e = "spoken", found, nil
				}
			}
			if r.Title != "" || r.Spoken != "" {
				log.Print(takeoverLookupLog(r, step, tracks, e))
			}
		}
		s.mu.Lock()
		if s.generation != g || s.lookupGeneration != lookup {
			s.mu.Unlock()
			return response{Error: "запрос заменён более новым"}
		}
		if e != nil {
			s.mu.Unlock()
			return response{Error: e.Error()}
		}
		index := -1
		lower := strings.ToLower(r.Query)
		if r.Action == "play" && !isLikedQuery(r.Query) && !strings.HasPrefix(lower, "альбом ") && !strings.HasPrefix(lower, "плейлист ") && !strings.Contains(r.Query, "list=") {
			index = 0
		}
		s.installQueueLocked(singleTrack(tracks, r.Single), index)
		s.state.PositionMS = 0
		s.saveLocked()
		s.mu.Unlock()
		s.startGuarded(0, true, 0, &g)
	case "select", "jump":
		s.mu.Lock()
		i := r.Index - 1
		tracks := s.latestSearch
		message := "номер вне результатов поиска"
		if r.Action == "jump" {
			tracks = s.state.Queue
			message = "номер вне очереди"
		}
		if i < 0 || i >= len(tracks) {
			s.mu.Unlock()
			return response{Error: message}
		}
		if r.Query != "" && r.Query != tracks[i].ID {
			s.mu.Unlock()
			return response{Error: "список изменился; обновите его и выберите трек снова"}
		}
		s.installQueueLocked(tracks, i)
		s.state.PositionMS = 0
		s.mu.Unlock()
		s.start(0, true)
	case "next", "previous", "resume", "pause", "toggle", "stop", "seek", "announce-on", "announce-off":
		s.mu.Lock()
		s.lookupGeneration++
		if r.Action == "toggle" {
			r.Action = "resume"
			if s.state.Status == "playing" || s.state.Status == "buffering" || s.state.Status == "searching" {
				r.Action = "pause"
			}
		}
		switch r.Action {
		case "announce-on", "announce-off":
			s.state.Announce = r.Action == "announce-on"
		case "pause":
			if s.player != nil {
				s.player.send("pause")
				s.state.Status = "paused"
			} else if s.state.Status == "buffering" || s.state.Status == "searching" {
				s.stopLocked()
				s.state.Status = "paused"
			} else {
				s.mu.Unlock()
				return response{Error: "плеер не запущен"}
			}
		case "resume":
			if s.player != nil {
				s.player.send("resume")
				s.state.Status = "playing"
			} else {
				pos := int64(0)
				s.mu.Unlock()
				s.start(pos, false)
				v := s.snapshot()
				return response{State: &v}
			}
		case "stop":
			s.stopLocked()
			s.state.Status = "stopped"
			s.state.PositionMS = 0
			s.state.Error = ""
		case "seek":
			if r.PositionMS < 0 || r.PositionMS > 7200000 {
				s.mu.Unlock()
				return response{Error: "нужна позиция от 0 до 7200 секунд"}
			}
			if len(s.state.Queue) == 0 {
				s.mu.Unlock()
				return response{Error: "плеер не запущен"}
			}
			if r.PositionMS > 0 && s.player != nil && !s.player.source.hasSeekIndex() {
				s.mu.Unlock()
				return response{Error: "этот аудиопоток не поддерживает перемотку"}
			}
			// Restart the track from the fragment that contains the position (see seek.go).
			s.mu.Unlock()
			s.start(max(r.PositionMS, 0), false)
			v := s.snapshot()
			return response{State: &v}
		case "next", "previous":
			step := 1
			if r.Action == "previous" {
				step = -1
			}
			i := s.state.Index + step
			if i < 0 || i >= len(s.state.Queue) {
				s.mu.Unlock()
				return response{Error: "достигнут край очереди"}
			}
			s.state.Index = i
			s.state.PositionMS = 0
			s.mu.Unlock()
			s.start(0, true)
			v := s.snapshot()
			return response{State: &v}
		}
		s.saveLocked()
		s.mu.Unlock()
	case "voice":
		a, q, ok := s.voiceAction(r.Query)
		if !ok && s.getSettings().YouTubeOnly {
			log.Printf("voice takeover: youtube_only suppressing non-YouTube music, will use AliceResponse fallback")
		}
		if !ok {
			return response{Error: "нет команды YouTube Music"}
		}
		if a == "seek" {
			spec, ok := parseSeekVoice(r.Query)
			if !ok {
				return response{Error: "не понял, куда перемотать"}
			}
			v := s.snapshot()
			if len(v.Queue) == 0 || v.Index < 0 || v.Index >= len(v.Queue) {
				return response{Error: "плеер не запущен"}
			}
			pos := spec.target(v.PositionMS, v.Queue[v.Index].DurationMS)
			log.Printf("voice seek: text=%q spec=%+v current=%d dur=%d target=%d", r.Query, spec, v.PositionMS, v.Queue[v.Index].DurationMS, pos)
			cancelDialog()
			time.Sleep(120 * time.Millisecond)
			return s.command(ctx, request{Action: "seek", PositionMS: pos})
		}
		if a == "what" {
			v := s.snapshot()
			if len(v.Queue) > 0 {
				go func() {
					s.speechMu.Lock()
					defer s.speechMu.Unlock()
					t := v.Queue[v.Index]
					if err := speakOwned(t.Artists + ". " + t.Title); err != nil {
						log.Print("track announcement not confirmed")
					}
				}()
			}
			return response{State: &v}
		}
		if msg := ratingAnnouncement(a); msg != "" {
			res := s.command(ctx, request{Action: a})
			if res.Error != "" {
				return res
			}
			go func() {
				s.speechMu.Lock()
				defer s.speechMu.Unlock()
				if err := speak(msg); err != nil {
					log.Print("rating announcement not confirmed")
				}
			}()
			return res
		}
		if a == "repeat" || a == "repeat-on" || a == "repeat-off" {
			res := s.command(ctx, request{Action: a})
			if res.Error != "" {
				return res
			}
			msg := "Повтор выключен"
			if res.State != nil && res.State.Repeat {
				msg = "Повтор включён"
			}
			go func() {
				s.speechMu.Lock()
				defer s.speechMu.Unlock()
				if err := speak(msg); err != nil {
					log.Print("repeat announcement not confirmed")
				}
			}()
			return res
		}
		cancelDialog()
		time.Sleep(120 * time.Millisecond)
		return s.command(ctx, request{Action: a, Query: q})
	default:
		return response{Error: "неизвестная команда"}
	}
	v := s.snapshot()
	return response{State: &v}
}
func (s *Server) start(offset int64, announce bool) {
	s.startGuarded(offset, announce, 0, nil)
}
func (s *Server) startGuarded(offset int64, announce bool, attempt int, expected *uint64) {
	s.mu.Lock()
	if expected != nil && s.generation != *expected {
		s.mu.Unlock()
		return
	}
	if s.closing || len(s.state.Queue) == 0 {
		s.mu.Unlock()
		return
	}
	s.stopLocked()
	g := s.generation
	t := s.state.Queue[s.state.Index]
	s.state.Status = "buffering"
	s.state.Error = ""
	s.state.PositionMS = offset
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	s.prepCancel = cancel
	options := s.settingsLocked()
	say := announce && s.state.Announce && options.AnnounceText != ""
	announcement := trackAnnouncement(options.AnnounceText, t)
	s.saveLocked()
	s.mu.Unlock()
	go func() {
		defer cancel()
		speechDone := make(chan struct{})
		if say {
			go func() {
				s.speechMu.Lock()
				if e := speak(announcement); e != nil {
					log.Print("native announcement not confirmed")
				}
				s.speechMu.Unlock()
				close(speechDone)
			}()
		} else {
			close(speechDone)
		}
		src, err := s.catalog.resolve(ctx, t.ID)
		var win *seekWindow
		if err == nil && offset > 0 {
			var werr error
			if win, werr = s.catalog.seekWindow(ctx, src, offset); werr != nil {
				err = fmt.Errorf("не удалось перемотать: %v", werr)
			}
		}
		select {
		case <-speechDone:
		case <-ctx.Done():
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.generation != g || s.closing {
			return
		}
		if err != nil {
			var unavailable unavailableTrack
			if offset == 0 && errors.As(err, &unavailable) && s.state.Index+1 < len(s.state.Queue) {
				log.Printf("skipping unavailable track=%s reason=%s", t.ID, logSafe(err.Error()))
				s.state.Index++
				s.state.PositionMS = 0
				s.saveLocked()
				// Never extend radio or wrap here: an inaccessible queue must
				// terminate, with a single error announcement at its end.
				go s.startGuarded(0, false, 0, &g)
				return
			}
			s.state.Status = "error"
			s.state.Error = err.Error()
			s.notifyFailure(g)
			s.saveLocked()
			return
		}
		tokenBytes := make([]byte, 16)
		rand.Read(tokenBytes)
		token := hex.EncodeToString(tokenBytes)
		exe, _ := os.Executable()
		cmd := exec.Command(filepath.Join(filepath.Dir(exe), "ytm-alice-player"), "http://"+relayAddr+"/audio/"+token)
		cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH=/system/vendor/quasar:/system/vendor/quasar/libs")
		in, e := cmd.StdinPipe()
		if e != nil {
			s.failLocked("не удалось создать плеер")
			return
		}
		out, e := cmd.StdoutPipe()
		if e != nil {
			in.Close()
			s.failLocked("не удалось создать плеер")
			return
		}
		// The helper sees only a random loopback URL; never the signed CDN URL.
		playerLog, logErr := os.OpenFile("/tmp/ytm-alice-player.log", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if logErr == nil {
			cmd.Stderr = playerLog
			defer playerLog.Close()
		} else {
			cmd.Stderr = io.Discard
		}
		p := &nativePlayer{cmd: cmd, in: in, token: token, source: src, attempt: attempt, window: win}
		if win != nil {
			s.state.PositionMS = win.startMS
		}
		s.player = p
		if e = cmd.Start(); e != nil {
			s.player = nil
			in.Close()
			s.failLocked("штатный GStreamer недоступен")
			return
		}
		go s.monitor(p, g, out)
		go s.fillRadio(g, t.ID)
	}()
}
func (s *Server) failLocked(message string) {
	s.state.Status = "error"
	s.state.Error = message
	s.notifyFailure(s.generation)
	s.saveLocked()
}
func (s *Server) monitor(p *nativePlayer, g uint64, out io.ReadCloser) {
	scanner := bufio.NewScanner(out)
	natural := false
	for scanner.Scan() {
		var ev struct {
			Event      string `json:"event"`
			PositionMS int64  `json:"position_ms"`
		}
		if json.Unmarshal(scanner.Bytes(), &ev) != nil {
			continue
		}
		s.mu.Lock()
		if s.player != p || s.generation != g {
			s.mu.Unlock()
			break
		}
		switch ev.Event {
		case "playing":
			s.state.Status = "playing"
			s.saveLocked()
		case "paused":
			if s.state.Status != "buffering" {
				s.state.Status = "paused"
			}
		case "position":
			s.state.PositionMS = ev.PositionMS
			// tfdtWriter always rebases timestamps to zero. Keep the offset
			// after playback passes the original seek target as well.
			if p.window != nil {
				s.state.PositionMS = p.window.startMS + ev.PositionMS
			}
		case "eos":
			natural = true
		case "error":
			// The helper may still be retried below. Announce only the
			// terminal failure, not both this event and process termination.
			s.state.Error = "ошибка воспроизведения YouTube"
		}
		s.mu.Unlock()
	}
	err := p.cmd.Wait()
	p.in.Close()
	s.mu.Lock()
	if s.player != p || s.generation != g {
		s.mu.Unlock()
		return
	}
	s.player = nil
	if !natural || err != nil {
		if !s.closing {
			if p.attempt == 0 && s.state.PositionMS < 3000 {
				s.state.Status = "buffering"
				s.state.Error = ""
				s.mu.Unlock()
				go func() {
					s.catalog.discardStream(p.source)
					time.Sleep(300 * time.Millisecond)
					s.startGuarded(0, false, 1, &g)
				}()
				return
			}
			s.failLocked("аудиопоток прерван")
		}
		s.mu.Unlock()
		return
	}
	s.state.Status = "buffering"
	id := s.state.Queue[s.state.Index].ID
	s.mu.Unlock()
	s.finishQueue(g, id)
}
func (s *Server) relay(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "HEAD" {
		w.WriteHeader(405)
		return
	}
	s.mu.Lock()
	p := s.player
	if p == nil || r.URL.Path != "/audio/"+p.token {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	src := p.source
	win := p.window
	s.mu.Unlock()
	if win != nil {
		if r.Method == "HEAD" {
			w.Header().Set("Content-Type", src.mime)
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", strconv.FormatInt(win.length(src), 10))
			w.WriteHeader(http.StatusOK)
			return
		}
		s.relayWindow(w, r, p, src, win)
		return
	}
	if r.Method == "HEAD" {
		w.Header().Set("Content-Type", src.mime)
		w.Header().Set("Accept-Ranges", "bytes")
		if src.length > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(src.length, 10))
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	start, end, err := byteRange(r.Header.Get("Range"), src.length)
	if err != nil {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", src.length))
		w.WriteHeader(416)
		return
	}
	s.relayAudio(w, r, p, src, start, end)
}

func byteRange(header string, length int64) (int64, int64, error) {
	if length <= 0 {
		return 0, 0, errors.New("unknown length")
	}
	if header == "" {
		return 0, length - 1, nil
	}
	if !strings.HasPrefix(header, "bytes=") || strings.Contains(header, ",") {
		return 0, 0, errors.New("invalid range")
	}
	pair := strings.SplitN(strings.TrimPrefix(header, "bytes="), "-", 2)
	if len(pair) != 2 {
		return 0, 0, errors.New("invalid range")
	}
	start, end := int64(0), length-1
	var err error
	if pair[0] == "" {
		n, e := strconv.ParseInt(pair[1], 10, 64)
		if e != nil || n <= 0 {
			return 0, 0, errors.New("invalid suffix")
		}
		start = length - n
		if start < 0 {
			start = 0
		}
	} else {
		start, err = strconv.ParseInt(pair[0], 10, 64)
		if err != nil || start < 0 || start >= length {
			return 0, 0, errors.New("invalid start")
		}
		if pair[1] != "" {
			end, err = strconv.ParseInt(pair[1], 10, 64)
			if err != nil || end < start {
				return 0, 0, errors.New("invalid end")
			}
			if end >= length {
				end = length - 1
			}
		}
	}
	return start, end, nil
}
func normalize(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r == ',' || r == '.' || r == '!' || r == '?' || r == '«' || r == '»' {
			return -1
		}
		return r
	}, strings.ToLower(s))), " ")
}
func voiceAction(text string) (string, string, bool) {
	q := normalize(text)
	q = strings.TrimSpace(strings.TrimPrefix(q, "алиса "))
	q = strings.TrimSpace(strings.TrimSuffix(q, " пожалуйста"))
	if _, ok := parseSeekVoice(q); ok {
		return "seek", "", true
	}
	for _, phrase := range []string{"включи музыку на ютубе", "поставь музыку на ютубе", "включи музыку в youtube music", "включи рекомендации", "включи рекомендации на ютубе", "включи youtube music", "включи ютуб музыку"} {
		if q == phrase {
			return "recommendations", "", true
		}
	}
	if q == "перемешай очередь" || q == "включи перемешивание" {
		return "shuffle-on", "", true
	}
	if q == "выключи перемешивание" {
		return "shuffle-off", "", true
	}
	if q == "поставь мои лайки" || q == "включи мои лайки" || q == "включи понравившиеся" {
		return "play", "мои лайки", true
	}
	// Ratings of the current track. «Поставь лайк» must be checked before the
	// generic «поставь …» music shorthand below.
	ratings := []struct {
		action  string
		phrases []string
	}{
		{"like", []string{"лайк", "поставь лайк", "поставь лайк на трек", "поставь лайк на этот трек", "поставь лайк этому треку", "поставь сердечко", "залайкай", "мне нравится этот трек", "мне нравится эта песня"}},
		{"dislike", []string{"дизлайк", "поставь дизлайк", "поставь дизлайк на трек", "поставь дизлайк на этот трек", "поставь дизлайк этому треку", "мне не нравится этот трек", "мне не нравится эта песня"}},
		{"unlike", []string{"убери лайк", "убери лайк с трека", "убери лайк с этого трека", "сними лайк", "сними лайк с трека"}},
		{"undislike", []string{"убери дизлайк", "убери дизлайк с трека", "убери дизлайк с этого трека", "сними дизлайк", "сними дизлайк с трека", "сними дизлайк с этого трека"}},
		{"unrate", []string{"убери оценку", "убери оценку трека", "сбрось оценку", "убери реакцию"}},
	}
	for _, rating := range ratings {
		for _, phrase := range rating.phrases {
			if q == phrase {
				return rating.action, "", true
			}
		}
	}
	// Repeat of the current track: a bare «повтор» toggles it, while explicit
	// «включи» and «выключи» only set the requested state. These must run
	// before the generic play shorthand.
	for _, phrase := range []string{"повтор", "репит", "повтори", "повтори трек", "повтори эту песню"} {
		if q == phrase {
			return "repeat", "", true
		}
	}
	for _, phrase := range []string{"включи повтор", "включи репит", "включи повтор трека", "включи репит трека", "включи повтор песни", "поставь на повтор", "поставь трек на повтор", "зацикли трек", "зацикли эту песню"} {
		if q == phrase {
			return "repeat-on", "", true
		}
	}
	for _, phrase := range []string{"выключи повтор", "выключи репит", "отключи повтор", "отключи репит", "убери повтор", "убери репит", "сними повтор", "не повторяй", "не повторяй трек"} {
		if q == phrase {
			return "repeat-off", "", true
		}
	}
	controls := map[string]string{"дальше": "next", "следующий трек": "next", "следующая песня": "next", "назад": "previous", "предыдущий трек": "previous", "предыдущая песня": "previous", "пауза": "pause", "поставь на паузу": "pause", "продолжи": "resume", "продолжи музыку": "resume", "стоп": "stop", "выключи музыку": "stop", "выключи ютуб": "stop", "что сейчас играет": "what", "что играет": "what"}
	if a, ok := controls[q]; ok {
		return a, "", true
	}
	for _, p := range []string{"включи на ютубе ", "включи в ютубе ", "включи на youtube ", "включи youtube music ", "включи ютуб музыку ", "включи ютуб ", "поставь на ютубе ", "поставь в ютубе ", "поставь на youtube ", "поставь youtube music ", "поставь ютуб ", "ютуб музыка ", "youtube music "} {
		if strings.HasPrefix(q, p) {
			query := strings.TrimSpace(q[len(p):])
			if query != "" {
				return "play", query, true
			}
		}
	}
	// «Ютуб» anywhere in a music request: «включи трек numb с ютуба». Alice
	// itself treats these as a video request and refuses on a speaker.
	if mentionsYouTube(q) {
		for _, verb := range []string{"включи ", "поставь ", "запусти ", "найди ", "сыграй "} {
			if !strings.HasPrefix(q, verb) {
				continue
			}
			query := withoutYouTube(strings.TrimSpace(q[len(verb):]))
			for _, noun := range []string{"песню ", "трек ", "композицию ", "музыку "} {
				query = strings.TrimSpace(strings.TrimPrefix(query, noun))
			}
			switch query {
			case "", "музыку", "песню", "трек", "что-нибудь":
				return "recommendations", "", true
			}
			return "play", query, true
		}
	}
	for _, verb := range []string{"поставь ", "включи "} {
		if !strings.HasPrefix(q, verb) {
			continue
		}
		query := strings.TrimSpace(strings.TrimPrefix(q, verb))
		// Explicit music nouns take precedence: a song may itself contain words
		// such as "свет" or "таймер". Retain album/playlist nouns for the catalog.
		for _, noun := range []string{"песню ", "трек ", "композицию ", "музыку ", "альбом ", "плейлист "} {
			if strings.HasPrefix(query, noun) {
				if noun != "альбом " && noun != "плейлист " {
					query = strings.TrimSpace(strings.TrimPrefix(query, noun))
				}
				if query != "" {
					return "play", query, true
				}
			}
		}
		// Bare "включи" can name an arbitrary smart-home device or scene.
		// "Поставь <artist/title>" is the shorthand for music; native device,
		// timer and built-in content requests still belong to Alice.
		if verb == "поставь " && query != "" && !nativeVoiceTarget(query) {
			return "play", query, true
		}
	}
	return "", "", false
}

func nativeVoiceTarget(query string) bool {
	words := strings.Fields(query)
	if len(words) == 0 {
		return true
	}
	first := words[0]
	for _, stem := range []string{"на", "в", "песню", "трек", "композицию", "альбом", "плейлист", "музык", "мою", "мой", "мои", "свою", "любим", "что-нибудь", "таймер", "будильник", "напомин", "свет", "ламп", "люстр", "розет", "телевизор", "кондиционер", "увлажн", "пылесос", "чайник", "температур", "отоплен", "режим", "громк", "звук", "радио", "сказк", "подкаст", "новост", "погод", "блютуз", "bluetooth"} {
		if (stem == "на" || stem == "в") && first != stem {
			continue
		}
		if strings.HasPrefix(first, stem) {
			return true
		}
	}
	for _, word := range words {
		for _, unit := range []string{"минут", "секунд", "градус", "процент"} {
			if strings.HasPrefix(word, unit) {
				return true
			}
		}
	}
	return false
}
func (s *Server) voiceLoop(ctx context.Context) {
	voiceEnabled := os.Getenv("YTM_ALICE_VOICE") != "0"
	last := ""
	lastTime := time.Time{}
	var routedRequests, takenOver []string
	take := func(c net.Conn, id string, req request, reason string) {
		takenOver = append(takenOver, id)
		if len(takenOver) > 64 {
			takenOver = takenOver[1:]
		}
		c.SetWriteDeadline(time.Now().Add(time.Second))
		if err := frameWrite(c, rpc(8, pi(1, 3))); err != nil {
			log.Print("native dialog cancellation not confirmed")
		}
		log.Printf("voice takeover: %s %s", req.Action, reason)
		go func() {
			c, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			if res := s.command(c, req); res.Error != "" {
				log.Print("voice takeover failed: " + logSafe(res.Error))
			}
		}()
	}
	for ctx.Err() == nil {
		c, e := net.DialTimeout("tcp", voiceIPCAddress(), time.Second)
		if e != nil {
			time.Sleep(time.Second)
			continue
		}
		// One long-lived subscription: an idle gap is not a disconnect.
		// Reconnecting after every quiet 2 s (~1800 times an hour) made Alice
		// replies slower the longer platformd ran. Shutdown closes the socket
		// to unblock the read.
		stop := context.AfterFunc(ctx, func() { c.Close() })
		for ctx.Err() == nil {
			raw, e := frameRead(c)
			if e != nil {
				break
			}
			ev := decodeAlice(raw)
			if ev.HasState {
				s.aliceIdle.Store(ev.State == 0)
				s.mu.Lock()
				p := s.player
				s.mu.Unlock()
				if p != nil {
					if ev.State == 0 {
						p.send("volume 1")
					} else {
						p.send("volume 0.2")
					}
				}
			}
			// External voice routers own the dialog. Keep ducking and idle events above.
			if !voiceEnabled {
				continue
			}
			q := normalize(ev.Text)
			a, _, ok := s.voiceAction(q)
			if ev.HasState && ev.State != 3 && !(ok && ev.State == 1 && ev.Final) {
				continue
			}
			fresh := ev.RequestID != "" && !slices.Contains(takenOver, ev.RequestID)
			if !ok && fresh && len(ev.Response) > 0 && s.getSettings().YouTubeOnly {
				// Alice found nothing for a music request.
				if query, isMusic := musicRequest(ev.Text); isMusic {
					if aliceGaveUp(ev) {
						take(c, ev.RequestID, request{Action: "play", Query: query, Spoken: query}, "after Alice found nothing")
						continue
					}
				}
			}
			if !ok {
				// Early final-ASR cancellation: cancel the dialog on the
				// event connection before the cloud starts its player or
				// subscription speech. This is the same cancellation that
				// upstream does at line 1037-1050, but we need it here because
				// voiceAction returned ok=false (YouTubeOnly suppressed the
				// initial action), so the outer early-cancel path is skipped.
				if ev.RequestID != "" {
					c.SetWriteDeadline(time.Now().Add(time.Second))
					if err := frameWrite(c, rpc(8, pi(1, 3))); err != nil {
						log.Print("early voice cancellation not confirmed")
					}
				}
				if s.getSettings().YouTubeOnly {
					// The cloud chose its own music player: cancel it and play
					// the same request on YouTube Music instead.
					if m, found := parseNativeMusic(ev.Response); found && fresh {
						take(c, ev.RequestID, takeoverRequest(m, ev.Text), "from native "+m.Kind)
					} else if fresh && len(ev.Response) > 0 {
						// Without a Yandex Plus subscription the cloud offers no
						// music at all, or only asks to clarify, so waiting for a
						// music directive would leave the room silent. Replay the
						// spoken request on YouTube Music ourselves.
						if req, isMusic := musicFallbackRequest(ev.Text); isMusic {
							take(c, ev.RequestID, req, "without a cloud music answer")
						}
					}
					continue
				}
				// Let a native music request take over without mixing two players.
				_, nativeMusic := parseNativeMusic(ev.Response)
				if nativeMusic || strings.HasPrefix(strings.TrimPrefix(q, "алиса "), "включи музыку") || strings.Contains(q, "включи мою волну") {
					s.mu.Lock()
					s.stopLocked()
					s.state.Status = "stopped"
					s.state.Error = ""
					s.state.PositionMS = 0
					s.saveLocked()
					s.mu.Unlock()
				}
				continue
			}
			if a != "play" && a != "recommendations" {
				v := s.snapshot()
				if v.Status != "playing" && v.Status != "paused" && v.Status != "buffering" && v.Status != "error" {
					continue
				}
				// Native Bluetooth control already calls MPRIS; a second Next
				// from our speech listener would skip two tracks.
				if s.mediaConnected.Load() && (a == "next" || a == "previous" || a == "pause" || a == "resume") {
					continue
				}
				// With youtube_only, cloud will reply with subscription speech for
				// player controls too. Cancel early before it starts.
				if s.getSettings().YouTubeOnly && ev.RequestID != "" {
					c.SetWriteDeadline(time.Now().Add(time.Second))
					if err := frameWrite(c, rpc(8, pi(1, 3))); err != nil {
						log.Print("early voice cancellation not confirmed")
					}
				}
			}
			if ev.RequestID != "" {
				if slices.Contains(routedRequests, ev.RequestID) {
					continue
				}
				routedRequests = append(routedRequests, ev.RequestID)
				if len(routedRequests) > 64 {
					routedRequests = routedRequests[1:]
				}
				// A final ASR result can precede BUSY. Cancel on the existing
				// event connection before the cloud starts its player or subscription speech.
				c.SetWriteDeadline(time.Now().Add(time.Second))
				if err := frameWrite(c, rpc(8, pi(1, 3))); err != nil {
					log.Print("early voice cancellation not confirmed")
				}
			} else if q == last && time.Since(lastTime) < 10*time.Second {
				continue
			}
			last = q
			lastTime = time.Now()
			log.Printf("voice route: %s", a)
			go func(text string) {
				c, cancel := context.WithTimeout(ctx, 45*time.Second)
				defer cancel()
				res := s.command(c, request{Action: "voice", Query: text})
				if res.Error != "" {
					log.Print("voice music request failed: " + logSafe(res.Error))
				}
			}(ev.Text)
		}
		stop()
		c.Close()
		s.aliceIdle.Store(false)
		if ctx.Err() == nil {
			time.Sleep(time.Second)
		}
	}
}
func stationCertPool(paths ...string) *x509.CertPool {
	roots, _ := x509.SystemCertPool()
	if roots == nil {
		roots = x509.NewCertPool()
	}
	for _, path := range paths {
		if pem, err := os.ReadFile(path); err == nil {
			roots.AppendCertsFromPEM(pem)
		}
	}
	return roots
}
func newCatalog() *Catalog {
	roots := stationCertPool("/system/vendor/quasar/certs/ca-certificates.crt", "/system/vendor/quasar/ca-certificates.crt")
	h := &http.Client{Timeout: 40 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, MaxIdleConns: 4, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, ResponseHeaderTimeout: 15 * time.Second}}
	return &Catalog{http: h, cache: map[string]catalogEntry{}, streams: map[string]streamInfo{}}
}
func serve() error {
	debug.SetMemoryLimit(48 << 20)
	debug.SetGCPercent(50)
	if e := os.MkdirAll(dataDir(), 0700); e != nil {
		return e
	}
	if e := os.MkdirAll(runDir(), 0700); e != nil {
		return e
	}
	// An existing live socket belongs to another service instance.
	if c, e := net.DialTimeout("unix", socketPath(), time.Second); e == nil {
		c.Close()
		return errors.New("ytm-alice уже запущен")
	}
	os.Remove(socketPath())
	listener, e := net.Listen("unix", socketPath())
	if e != nil {
		return e
	}
	defer listener.Close()
	defer os.Remove(socketPath())
	os.Chmod(socketPath(), 0600)
	os.WriteFile(filepath.Join(runDir(), "pid"), []byte(strconv.Itoa(os.Getpid())), 0600)
	defer os.Remove(filepath.Join(runDir(), "pid"))
	s := &Server{state: State{Version: version, Status: "stopped", Announce: true, Queue: []Track{}}, catalog: newCatalog()}
	if err := s.loadSettings(); err != nil {
		return err
	}
	if err := s.catalog.loadAuth(); err != nil {
		log.Print(err)
	}
	if raw, e := os.ReadFile(filepath.Join(dataDir(), "state.json")); e == nil {
		json.Unmarshal(raw, &s.state)
		s.state.Version = version
		s.state.Status = "stopped"
		s.state.PositionMS = 0
		s.state.Error = ""
		if s.state.Index < 0 || s.state.Index >= len(s.state.Queue) {
			s.state.Index = 0
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	closeWeb, webErr := s.startWeb()
	if webErr != nil {
		log.Print("web panel unavailable: ", webErr)
	} else {
		defer closeWeb()
	}
	httpServer := &http.Server{Addr: relayAddr, Handler: http.HandlerFunc(s.relay), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	errCh := make(chan error, 1)
	go func() { errCh <- httpServer.ListenAndServe() }()
	go s.voiceLoop(ctx)
	go s.mediaLoop(ctx)
	go s.castLoop(ctx)
	go s.ratingLoop(ctx)
	indicatorDone := make(chan struct{})
	go func() {
		defer close(indicatorDone)
		s.indicatorLoop(ctx)
	}()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.controlConnection(ctx, conn)
		}
	}()
	log.Print("ytm-alice ", version, " ready; native Alice, local control, direct YouTube (fork)")
	select {
	case <-ctx.Done():
	case e = <-errCh:
	}
	s.mu.Lock()
	s.closing = true
	s.stopLocked()
	s.state.Status = "stopped"
	s.saveLocked()
	s.mu.Unlock()
	cancel()
	<-indicatorDone // Restore firmware LED triggers before the process exits.
	httpServer.Close()
	return e
}
func call(r request) (response, error) {
	c, e := net.DialTimeout("unix", socketPath(), 2*time.Second)
	if e != nil {
		return response{}, errors.New("ytm-alice не запущен: ytm-alice daemon start")
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(50 * time.Second))
	if e = json.NewEncoder(c).Encode(r); e != nil {
		return response{}, e
	}
	var out response
	e = json.NewDecoder(io.LimitReader(c, maxControlResponseBytes)).Decode(&out)
	return out, e
}
func printResponse(out response, asJSON bool) {
	if asJSON {
		json.NewEncoder(os.Stdout).Encode(out)
		return
	}
	if out.Error != "" {
		fmt.Fprintln(os.Stderr, out.Error)
		return
	}
	if out.Settings != nil {
		raw, _ := json.MarshalIndent(out.Settings, "", "  ")
		fmt.Println(string(raw))
		return
	}
	if out.TVLogin != nil && out.Auth == nil {
		printTVLogin(out.TVLogin)
		return
	}
	if out.Auth != nil {
		printAuth(out.Auth)
		return
	}
	if out.Playlists != nil {
		for i, p := range out.Playlists {
			fmt.Printf("%2d. %s\n    ytm-alice playlist %s\n", i+1, p.Title, p.ID)
		}
		return
	}
	if out.State != nil {
		s := out.State
		fmt.Printf("YouTube Music · %s · %s\n", s.Version, s.Status)
		if len(s.Queue) > 0 && s.Index >= 0 && s.Index < len(s.Queue) {
			t := s.Queue[s.Index]
			fmt.Printf("▶ %s — %s\n  %d/%d · %d:%02d / %d:%02d\n", t.Artists, t.Title, s.Index+1, len(s.Queue), s.PositionMS/60000, s.PositionMS/1000%60, t.DurationMS/60000, t.DurationMS/1000%60)
		}
		if s.Error != "" {
			fmt.Println("Ошибка:", s.Error)
		}
	} else {
		for i, t := range out.Tracks {
			fmt.Printf("%2d. %s — %s\n", i+1, t.Artists, t.Title)
		}
	}
}
func help() {
	fmt.Println("ytm-alice " + version + ` · автономный YouTube Music для Яндекс Станций

Проверено на Станции Лайт 1 (YNDX-00025, yandexmicro).
На Станции Мини 2 с часами (yandexmini_2) подтверждены установка, запуск и воспроизведение.
Работа на остальных моделях пока не проверена.

  play "запрос или ссылка"   включить трек, альбом или плейлист
  search "запрос"            поиск; select N — выбрать результат
  jump N                     включить трек из текущей очереди
  login                      импорт JSON-сессии из stdin (клиент ПК: Firefox)
  login tv                   вход по коду через YouTube TV с автообновлением входа
  auth status | auth check   состояние / проверка входа
  logout                     удалить сессию YouTube Music
  liked | playlists          лайки / личные плейлисты
  playlist ID                включить личный плейлист
  play "мои лайки"            включить понравившиеся
  web status                 адреса локальной HTTP-панели
  status | queue             состояние и очередь
  pause | resume | toggle | stop  управление воспроизведением
  seek СЕКУНДЫ              перейти к позиции (ближайший аудиофрагмент)
  next | previous            следующий / предыдущий трек
  like | dislike             лайк / дизлайк текущему треку
  unlike | undislike         убрать лайк / дизлайк
  repeat | repeat-off        повтор текущего трека: вкл/выкл (repeat-on — вкл)
  announce-on | announce-off  фраза Алисы перед музыкой
  recommendations            персональные рекомендации (нужен вход)
  shuffle-on | shuffle-off   перемешивание очереди
  config get                 постоянные настройки
  config set КЛЮЧ ЗНАЧЕНИЕ    изменить настройку; порт — после перезапуска
  ui                         интерактивное меню
  --json КОМАНДА              машиночитаемый ответ

Голосом: «Алиса, включи на ютубе …».
Без аргументов открывается меню; фоновый режим — serve.
Автозапуск: ytm-alice daemon install.`)
}
func ui() error {
	reader := bufio.NewScanner(os.Stdin)
	fmt.Println("ytm-alice · / запрос — поиск, p запрос — включить, номер — выбрать")
	fmt.Println("n/b — дальше/назад, space — пауза/продолжить, s — стоп, q — выход")
	for {
		out, e := call(request{Action: "status"})
		if e != nil {
			return e
		}
		printResponse(out, false)
		fmt.Print("ytm> ")
		if !reader.Scan() {
			return reader.Err()
		}
		line := reader.Text()
		trim := strings.TrimSpace(line)
		var r request
		switch {
		case trim == "q":
			return nil
		case strings.HasPrefix(trim, "/"):
			r = request{Action: "search", Query: strings.TrimSpace(trim[1:])}
		case strings.HasPrefix(trim, "p "):
			r = request{Action: "play", Query: strings.TrimSpace(trim[2:])}
		case trim == "n":
			r.Action = "next"
		case trim == "b":
			r.Action = "previous"
		case trim == "s":
			r.Action = "stop"
		case trim == "":
			r.Action = "pause"
			if out.State != nil && out.State.Status == "paused" {
				r.Action = "resume"
			}
		default:
			n, e := strconv.Atoi(trim)
			if e != nil {
				continue
			}
			r = request{Action: "select", Index: n}
		}
		out, e = call(r)
		if e != nil {
			return e
		}
		printResponse(out, false)
	}
}
func main() {
	args := os.Args[1:]
	asJSON := false
	for i := 0; i < len(args); {
		if args[i] == "--json" {
			asJSON = true
			args = append(args[:i], args[i+1:]...)
		} else {
			i++
		}
	}
	if len(args) == 0 {
		if info, e := os.Stdin.Stat(); e == nil && info.Mode()&os.ModeCharDevice != 0 && !asJSON {
			args = []string{"ui"}
		} else {
			args = []string{"status"}
		}
	}
	if args[0] == "supervise" {
		if e := supervise(); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	}
	if args[0] == "serve" {
		if e := serve(); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	}
	switch args[0] {
	case "config":
		r, err := configRequest(args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		out, err := call(r)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		printResponse(out, asJSON)
		if out.Error != "" {
			os.Exit(1)
		}
		return
	case "web":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "web status")
			os.Exit(2)
		}
		if err := webCLI(args[1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	case "auth":
		if len(args) != 2 || (args[1] != "status" && args[1] != "check") {
			fmt.Fprintln(os.Stderr, "auth status|check")
			os.Exit(2)
		}
		args = []string{"auth-" + args[1]}
	case "logout":
		args = []string{"auth-logout"}
	case "login":
		if len(args) == 2 && args[1] == "tv" {
			os.Exit(tvLoginCLI(asJSON))
		}
		var auth Credentials
		if json.NewDecoder(io.LimitReader(os.Stdin, maxControlRequestBytes)).Decode(&auth) != nil {
			fmt.Fprintln(os.Stderr, "нужен JSON сессии из stdin; на ПК: ytm-alice login")
			os.Exit(2)
		}
		out, err := call(request{Action: "auth-import", Auth: &auth})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		printResponse(out, asJSON)
		if out.Error != "" {
			os.Exit(1)
		}
		return
	}
	switch args[0] {
	case "--rpc", "rpc":
		if e := rpcLoop(os.Stdin, os.Stdout, call); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	case "daemon":
		if len(args) != 2 {
			fmt.Fprintln(os.Stderr, "daemon start|stop|restart|install|uninstall")
			os.Exit(2)
		}
		if e := daemon(args[1]); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	case "--help", "-h", "help":
		help()
		return
	case "--version", "version":
		fmt.Println(version)
		return
	case "say":
		if e := speak(strings.Join(args[1:], " ")); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		fmt.Println("Native TTS completed")
		return
	case "ui":
		if e := ui(); e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		return
	case "probe":
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		c := newCatalog()
		if err := c.loadAuth(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		t, e := c.lookup(ctx, strings.Join(args[1:], " "))
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		fmt.Println("Found:", len(t), t[0].Title)
		src, e := c.resolve(ctx, t[0].ID)
		if e != nil {
			fmt.Fprintln(os.Stderr, e)
			os.Exit(1)
		}
		for _, offset := range []int64{0, src.length / 2} {
			end := offset + 65535
			if end >= src.length {
				end = src.length - 1
			}
			req, _ := http.NewRequestWithContext(ctx, "GET", src.url, nil)
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))
			resp, err := c.http.Do(req)
			if err != nil {
				fmt.Fprintln(os.Stderr, "stream network error")
				os.Exit(1)
			}
			n, readErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 65536))
			resp.Body.Close()
			fmt.Println("Stream offset", offset, "HTTP", resp.StatusCode, "bytes", n)
			if resp.StatusCode != 206 || readErr != nil || n != end-offset+1 {
				os.Exit(1)
			}
		}
		return
	}
	action := args[0]
	switch action {
	case "p":
		action = "play"
	case "n":
		action = "next"
	case "b":
		action = "previous"
	case "s":
		action = "status"
	case "q":
		action = "queue"
	}
	r := request{Action: action, Query: strings.Join(args[1:], " ")}
	if action == "select" || action == "jump" {
		n, e := strconv.Atoi(r.Query)
		if e != nil || n < 1 {
			fmt.Fprintln(os.Stderr, "нужен номер трека, начиная с 1")
			os.Exit(2)
		}
		r.Index = n
	}
	if action == "seek" {
		v, e := strconv.ParseFloat(r.Query, 64)
		if e != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 7200 {
			fmt.Fprintln(os.Stderr, "нужна позиция в секундах")
			os.Exit(2)
		}
		r.PositionMS = int64(v * 1000)
	}
	out, e := call(r)
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
	if action == "queue" && out.State != nil {
		out.Tracks = out.State.Queue
		if !asJSON {
			out.State = nil
		}
	}
	printResponse(out, asJSON)
	if out.Error != "" {
		os.Exit(1)
	}
}
