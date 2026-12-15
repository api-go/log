package collector

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/log"
)

const tailStreamLimit = 256

type tailStream struct {
	app, archive, key string
	committed         int64
}

func (s *Server) subscribeTail(apps map[string]bool) (chan struct{}, bool) {
	s.tailMu.Lock()
	defer s.tailMu.Unlock()
	if len(s.tails) >= 16 {
		return nil, false
	}
	if s.tails == nil {
		s.tails = make(map[chan struct{}]map[string]bool)
	}
	wake := make(chan struct{}, 1)
	s.tails[wake] = apps
	return wake, true
}

func (s *Server) wakeTails(app string) {
	s.tailMu.Lock()
	defer s.tailMu.Unlock()
	for wake, apps := range s.tails {
		if !apps[app] {
			continue
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (s *Server) tailStreams(apps []string, from, to int64) ([]tailStream, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var streams []tailStream
	for _, app := range apps {
		dir := filepath.Join(s.Dir, app)
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !entry.IsDir() || !validID.MatchString(name) {
				continue
			}
			cursor, err := readCursor(filepath.Join(dir, name))
			if err != nil {
				return nil, err
			}
			if cursor.Block == 0 || (cursor.IndexedFromStart && cursor.FirstTime > 0 && (cursor.LastTime < from || cursor.FirstTime >= to)) {
				continue
			}
			streams = append(streams, tailStream{app, name, app + "/" + name, cursor.Block})
			if len(streams) > tailStreamLimit {
				return nil, fmt.Errorf("too many active archive streams")
			}
		}
	}
	return streams, nil
}

func tailWrite(w http.ResponseWriter, controller *http.ResponseController, kind string, events []RecentEvent, offsets map[string]int64) error {
	if err := controller.SetWriteDeadline(time.Now().Add(25 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	id, err := cast.ToJSONBytes(offsets)
	if err != nil {
		return err
	}
	data, err := cast.ToJSONBytes(events)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", base64.RawURLEncoding.EncodeToString(id), kind, data)
	if err != nil {
		return err
	}
	return controller.Flush()
}

func (s *Server) tail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to := cast.Int64(q.Get("from")), cast.Int64(q.Get("to"))
	field, value, level, search := q.Get("field"), q.Get("value"), q.Get("level"), strings.ToLower(q.Get("q"))
	if from == 0 || !ValidRecentRange(from, to) || !ValidLogFieldFilter(field, value) || len(search) > 256 ||
		(level != "" && level != "warning" && level != "error") {
		http.Error(w, "invalid tail filter", 400)
		return
	}
	apps := []string{q.Get("app")}
	if apps[0] == "" && field == "traceid" {
		apps = q["scope"]
	}
	if len(apps) == 0 || len(apps) > 1000 {
		http.Error(w, "invalid application scope", 400)
		return
	}
	selected := map[string]bool{}
	unique := make([]string, 0, len(apps))
	for _, app := range apps {
		if !validApp.MatchString(app) {
			http.Error(w, "invalid application scope", 400)
			return
		}
		if !selected[app] {
			selected[app] = true
			unique = append(unique, app)
		}
	}
	var restored map[string]int64
	if last := r.Header.Get("Last-Event-ID"); last != "" {
		raw, err := base64.RawURLEncoding.DecodeString(last)
		if len(last) > 32000 || err != nil {
			http.Error(w, "invalid tail cursor", 400)
			return
		}
		restored, err = cast.FromJSON[map[string]int64](raw)
		if err != nil || len(restored) > tailStreamLimit {
			http.Error(w, "invalid tail cursor", 400)
			return
		}
		for key, offset := range restored {
			app, id, ok := strings.Cut(key, "/")
			if !ok || !selected[app] || !validID.MatchString(id) || offset < 0 {
				http.Error(w, "invalid tail cursor", 400)
				return
			}
		}
	}
	wake, ok := s.subscribeTail(selected)
	if !ok {
		http.Error(w, "too many log streams", 429)
		return
	}
	defer func() {
		s.tailMu.Lock()
		delete(s.tails, wake)
		s.tailMu.Unlock()
	}()
	streams, err := s.tailStreams(unique, from, to)
	if err != nil {
		http.Error(w, "could not open log stream", 503)
		return
	}
	offsets := make(map[string]int64, len(streams))
	for _, stream := range streams {
		if restored == nil {
			offsets[stream.key] = stream.committed
		} else {
			offsets[stream.key] = min(restored[stream.key], stream.committed)
		}
	}
	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	if err := tailWrite(w, controller, "ready", nil, offsets); err != nil {
		return
	}
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		for _, stream := range streams {
			for offsets[stream.key] < stream.committed {
				offset := offsets[stream.key]
				path := filepath.Join(s.Dir, stream.app, stream.archive, "logs.gz")
				events := make([]RecentEvent, 0)
				next, err := log.VisitArchiveBlock(path, offset, stream.committed, func(row int, line string, render func(func(log.ViewField)) string) error {
					if err := r.Context().Err(); err != nil {
						return err
					}
					event, fields := parseEventFields(line)
					if event.Time >= from && event.Time < to && (level == "" || event.Level == level) &&
						(field == "" || matchesLogField(fields, field, value)) && (search == "" || strings.Contains(strings.ToLower(line), search)) {
						events = append(events, makeRecentEvent(recordID(stream.app, stream.archive, offset, row), stream.app, event, render))
					}
					return nil
				})
				if err != nil {
					return
				}
				offsets[stream.key] = next
				if len(events) > 0 {
					if err := tailWrite(w, controller, "logs", events, offsets); err != nil {
						return
					}
				}
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if err := tailWrite(w, controller, "heartbeat", nil, offsets); err != nil {
				return
			}
		case <-wake:
		}
		streams, err = s.tailStreams(unique, from, to)
		if err != nil {
			return
		}
		active := make(map[string]int64, len(streams))
		for _, stream := range streams {
			active[stream.key] = offsets[stream.key]
		}
		offsets = active
	}
}

var tailHTTPClient = &http.Client{CheckRedirect: defaultClient.CheckRedirect}

func (c Client) Tail(ctx context.Context, filters url.Values, last string) (*http.Response, error) {
	return c.openStream(ctx, "/tail", filters, last)
}

func (c Client) openStream(ctx context.Context, path string, filters url.Values, last string) (*http.Response, error) {
	if c.Token == nil {
		return nil, errors.New("log collector token missing")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.URL, "/")+path+"?"+filters.Encode(), nil)
	if err != nil {
		return nil, err
	}
	secret := c.Token.Open()
	req.Header.Set("Authorization", "Bearer "+secret.String())
	secret.Close()
	if last != "" {
		req.Header.Set("Last-Event-ID", last)
	}
	client := c.HTTP
	if client == nil {
		client = tailHTTPClient
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, HTTPError{Status: response.StatusCode}
	}
	return response, nil
}
