package collector

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/file"
)

type Event struct {
	Time  int64
	Level string
	Line  string
}

type Bucket struct {
	Time    int64
	Warning int
	Error   int
}

type EventResult struct {
	LastReceived int64
	LastSeen     int64
	Buckets      []Bucket
	Events       []Event
}

func parseEvent(line string) Event {
	event, _ := parseEventFields(line)
	return event
}

func parseEventFields(line string) (Event, map[string]any) {
	event := Event{Line: line}
	var fields map[string]any
	if cast.UnmarshalJSON([]byte(line), &fields) == nil {
		for name, value := range fields {
			switch strings.ToLower(name) {
			case "logtype":
				event.Level = strings.ToLower(cast.String(value))
			case "logtime":
				event.Time = time.Unix(0, cast.Int64(value)).Unix()
			}
		}
	}
	if event.Level == "warn" {
		event.Level = "warning"
	}
	return event, fields
}

func indexEvent(index map[int64][]Event, event Event) {
	if event.Time <= 0 || (event.Level != "error" && event.Level != "warning") {
		return
	}
	minute := event.Time / 60 * 60
	index[minute] = append(index[minute], event)
}

func writeIndex(root string, offset int64, index map[int64][]Event) error {
	for minute, records := range index {
		dir := filepath.Join(root, "events", cast.String(minute))
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		path := filepath.Join(dir, cast.String(offset))
		if err := writeAtomic(path, records); err != nil {
			return err
		}
		counts := Bucket{Time: minute}
		for _, event := range records {
			if event.Level == "error" {
				counts.Error++
			} else {
				counts.Warning++
			}
		}
		if err := writeAtomic(path+".counts", counts); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	app := q.Get("app")
	from, to := cast.Int64(q.Get("from")), cast.Int64(q.Get("to"))
	seconds, limit := cast.Int64(q.Get("interval")), cast.Int(q.Get("limit"))
	if !validApp.MatchString(app) || from <= 0 || to <= from || to-from > 86400 || seconds < 60 || seconds > 86400 || limit < 0 || limit > 100 {
		http.Error(w, "invalid event query", 400)
		return
	}
	result := EventResult{Events: []Event{}}
	if last, ok := s.seen.Load(app); ok {
		result.LastSeen = last.(int64)
	}
	buckets := make(map[int64]Bucket)
	appDir := filepath.Join(s.Dir, app)
	archives, err := os.ReadDir(appDir)
	if err != nil && !os.IsNotExist(err) {
		http.Error(w, "could not read event index", 500)
		return
	}
	var outputBytes int
	for _, archive := range archives {
		if !archive.IsDir() || !validID.MatchString(archive.Name()) {
			continue
		}
		root := filepath.Join(appDir, archive.Name())
		s.mu.RLock()
		cursor, err := readCursor(root)
		if info, statErr := os.Stat(filepath.Join(root, "cursor")); statErr == nil {
			result.LastReceived = max(result.LastReceived, info.ModTime().Unix())
		}
		s.mu.RUnlock()
		if err != nil {
			http.Error(w, "could not read event cursor", 500)
			return
		}
		for minute := from / 60 * 60; minute < to; minute += 60 {
			dir := filepath.Join(root, "events", cast.String(minute))
			files, err := os.ReadDir(dir)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				http.Error(w, "could not read event bucket", 500)
				return
			}
			for _, entry := range files {
				name := entry.Name()
				offset := cast.Int64(name)
				if entry.IsDir() || name != cast.String(offset) || offset < 0 || offset >= cursor.Block {
					continue
				}
				path := filepath.Join(dir, name)
				if limit == 0 && minute >= from && minute+60 <= to && seconds%60 == 0 {
					data, err := file.ReadBytes(path + ".counts")
					var counts Bucket
					if err != nil || cast.UnmarshalJSON(data, &counts) != nil {
						http.Error(w, "could not decode event counts", 500)
						return
					}
					start := minute / seconds * seconds
					bucket := buckets[start]
					bucket.Time = start
					bucket.Warning += counts.Warning
					bucket.Error += counts.Error
					buckets[start] = bucket
					continue
				}
				data, err := file.ReadBytes(path)
				var records []Event
				if err != nil || cast.UnmarshalJSON(data, &records) != nil {
					http.Error(w, "could not decode event bucket", 500)
					return
				}
				for _, event := range records {
					if event.Time < from || event.Time >= to {
						continue
					}
					start := event.Time / seconds * seconds
					bucket := buckets[start]
					bucket.Time = start
					if event.Level == "error" {
						bucket.Error++
					} else {
						bucket.Warning++
					}
					buckets[start] = bucket
					if limit == 0 || len(event.Line) >= 512<<10 {
						continue
					}
					pos := sort.Search(len(result.Events), func(i int) bool { return result.Events[i].Time < event.Time })
					if pos >= limit {
						continue
					}
					result.Events = append(result.Events, Event{})
					copy(result.Events[pos+1:], result.Events[pos:])
					result.Events[pos] = event
					outputBytes += len(event.Line)
					for len(result.Events) > limit || outputBytes > 512<<10 {
						last := len(result.Events) - 1
						outputBytes -= len(result.Events[last].Line)
						result.Events[last] = Event{}
						result.Events = result.Events[:last]
					}
				}
			}
		}
	}
	result.Buckets = make([]Bucket, 0, len(buckets))
	for _, bucket := range buckets {
		result.Buckets = append(result.Buckets, bucket)
	}
	sort.Slice(result.Buckets, func(i, j int) bool { return result.Buckets[i].Time < result.Buckets[j].Time })
	respond(w, result)
}

// Events queries one bounded period. Set limit to zero for counts only.
func (c Client) Events(ctx context.Context, app string, from, to, interval int64, limit int) (EventResult, error) {
	query := url.Values{"app": {app}, "from": {cast.String(from)}, "to": {cast.String(to)}, "interval": {cast.String(interval)}, "limit": {cast.String(limit)}}
	var result EventResult
	err := c.call(ctx, http.MethodGet, "/events?"+query.Encode(), nil, nil, &result)
	return result, err
}
