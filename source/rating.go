package main

import (
	"context"
	"errors"
	"log"
	"time"
)

// YouTube Music ratings of the track that is currently playing. The internal
// endpoints are the same for the Music web client and the TV client, but the
// TV sign-in sends its OAuth token to www.youtube.com instead of cookies.
func ratingEndpoint(action string) (string, bool) {
	switch action {
	case "like":
		return "like/like", true
	case "dislike":
		return "like/dislike", true
	case "unlike", "undislike", "unrate":
		return "like/removelike", true
	}
	return "", false
}

func ratingValue(action string) string {
	switch action {
	case "like":
		return "like"
	case "dislike":
		return "dislike"
	}
	return ""
}

func ratingAnnouncement(action string) string {
	switch action {
	case "like":
		return "Лайк поставлен"
	case "dislike":
		return "Дизлайк поставлен"
	case "unlike":
		return "Лайк убран"
	case "undislike":
		return "Дизлайк убран"
	case "unrate":
		return "Оценка убрана"
	}
	return ""
}

// searchLikeStatus walks a player response and returns the first real rating
// the client would render. YouTube uses LIKE/DISLIKE/INDIFFERENT.
func searchLikeStatus(root any) (string, bool) {
	var walk func(any) (string, bool)
	walk = func(x any) (string, bool) {
		switch v := x.(type) {
		case map[string]any:
			if button, ok := v["likeButtonRenderer"].(map[string]any); ok {
				if status, _ := button["likeStatus"].(string); status != "" {
					return normalizeLikeStatus(status), true
				}
			}
			if entity, ok := v["likeStatusEntity"].(map[string]any); ok {
				if status, _ := entity["likeStatus"].(string); status != "" {
					return normalizeLikeStatus(status), true
				}
			}
			for _, value := range v {
				if status, ok := walk(value); ok {
					return status, true
				}
			}
		case []any:
			for _, value := range v {
				if status, ok := walk(value); ok {
					return status, true
				}
			}
		}
		return "", false
	}
	return walk(root)
}

func normalizeLikeStatus(status string) string {
	switch status {
	case "LIKE":
		return "like"
	case "DISLIKE":
		return "dislike"
	}
	return ""
}

func parseLikeStatus(root any) (string, bool) {
	page, _ := root.(map[string]any)
	// The transport controls describe the video that is actually open, while
	// the rest of the page can contain unrelated recommendations.
	for _, area := range []string{"transportControls", "frameworkUpdates"} {
		if value, ok := page[area]; ok {
			if status, found := searchLikeStatus(value); found {
				return status, true
			}
		}
	}
	return searchLikeStatus(root)
}

// ratingStatus reads the rating the official client shows for this track. The
// TV client exposes it in the same "next" response that renders the player.
func (c *Catalog) ratingStatus(ctx context.Context, trackID string) (string, error) {
	if !videoID.MatchString(trackID) {
		return "", errors.New("неверный ID трека")
	}
	if err := c.requireAuth(ctx); err != nil {
		return "", err
	}
	data, err := c.request(ctx, "next", map[string]any{"videoId": trackID})
	if err != nil {
		return "", err
	}
	status, ok := parseLikeStatus(data)
	if !ok {
		return "", errors.New("YouTube не вернул статус оценки")
	}
	return status, nil
}

func (s *Server) setRatingLocked(trackID, value string) {
	if s.ratings == nil {
		s.ratings = map[string]string{}
	}
	if s.ratingChecked == nil {
		s.ratingChecked = map[string]bool{}
	}
	if value == "" {
		delete(s.ratings, trackID)
	} else {
		s.ratings[trackID] = value
	}
	s.ratingChecked[trackID] = true
	delete(s.ratingRetry, trackID)
	delete(s.ratingFetching, trackID)
}

// ratingLoop mirrors the stock client: the like/dislike state comes from
// YouTube, not from the last local action. Each track is checked once, plus a
// short retry delay after a network error.
func (s *Server) ratingLoop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		id, ok := s.claimRatingCheck()
		if !ok {
			continue
		}
		s.fetchRating(ctx, id)
	}
}

func (s *Server) claimRatingCheck() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catalog == nil || s.catalog.credentials() == nil {
		return "", false
	}
	if s.catalog.authEpoch.Load() != s.ratingEpoch {
		s.ratingEpoch = s.catalog.authEpoch.Load()
		s.ratings = map[string]string{}
		s.ratingChecked = map[string]bool{}
		s.ratingFetching = map[string]bool{}
		s.ratingRetry = map[string]time.Time{}
	}
	if len(s.state.Queue) == 0 || s.state.Index < 0 || s.state.Index >= len(s.state.Queue) {
		return "", false
	}
	id := s.state.Queue[s.state.Index].ID
	if id == "" || s.ratingChecked[id] || s.ratingFetching[id] {
		return "", false
	}
	if until, ok := s.ratingRetry[id]; ok && time.Now().Before(until) {
		return "", false
	}
	if s.ratingFetching == nil {
		s.ratingFetching = map[string]bool{}
	}
	s.ratingFetching[id] = true
	return id, true
}

func (s *Server) fetchRating(ctx context.Context, trackID string) {
	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	value, err := s.catalog.ratingStatus(checkCtx, trackID)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ratingFetching, trackID)
	if err != nil {
		if s.ratingRetry == nil {
			s.ratingRetry = map[string]time.Time{}
		}
		s.ratingRetry[trackID] = time.Now().Add(30 * time.Second)
		log.Printf("rating status %s: %v", trackID, err)
		return
	}
	if s.ratingChecked[trackID] {
		// A voice or panel action arrived while the request was in flight.
		return
	}
	s.setRatingLocked(trackID, value)
}

func (c *Catalog) rate(ctx context.Context, trackID, action string) error {
	endpoint, ok := ratingEndpoint(action)
	if !ok {
		return errors.New("неизвестная оценка трека")
	}
	if !videoID.MatchString(trackID) {
		return errors.New("неверный ID трека")
	}
	if err := c.requireAuth(ctx); err != nil {
		return err
	}
	auth := c.credentials()
	if auth == nil {
		return errNoAccount
	}
	body := map[string]any{"target": map[string]any{"videoId": trackID}}
	if auth.isTV() {
		_, err := c.tvRequest(ctx, endpoint, body, auth)
		return err
	}
	_, err := c.requestWithClient(ctx, endpoint, body, auth, "WEB_REMIX")
	return err
}
