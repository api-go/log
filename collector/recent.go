package collector

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/api-go/cast"
	"github.com/api-go/log"
)

const MaxRecentLogs = 1000

type RecentEvent struct {
	ID        string
	App       string
	Time      int64
	Level     string
	Line      string
	Formatted string
	Fields    []log.ViewField
}

type RecentResult struct {
	Events  []RecentEvent
	Partial bool
}

func (s *Server) recent(w http.ResponseWriter, r *http.Request) {
	s.searchInit.Do(func() { s.searches = make(chan struct{}, 2) })
	select {
	case s.searches <- struct{}{}:
		defer func() { <-s.searches }()
	default:
		http.Error(w, "log search busy", http.StatusTooManyRequests)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	q := r.URL.Query()
	from, to := cast.Int64(q.Get("from")), cast.Int64(q.Get("to"))
	if !ValidRecentRange(from, to) {
		http.Error(w, "invalid time range", 400)
		return
	}
	field, value := q.Get("field"), q.Get("value")
	if !ValidLogFieldFilter(field, value) {
		http.Error(w, "invalid field filter", 400)
		return
	}
	topology := r.URL.Path == "/topology"
	app, level, query, limit := q.Get("app"), q.Get("level"), strings.ToLower(q.Get("q")), cast.Int(q.Get("limit"))
	if (!validApp.MatchString(app) && !(app == "" && (field == "traceid" || topology) && len(q["scope"]) > 0 && len(q["scope"]) <= 1000)) || (level != "" && level != "warning" && level != "error") || (topology && (app != "" || from <= 0 || to-from > 300)) || len(query) > 256 || limit < 1 || limit > MaxRecentLogs {
		http.Error(w, "invalid log query", 400)
		return
	}
	apps := []string{app}
	if app == "" && (field == "traceid" || topology) && len(q["scope"]) > 0 {
		apps = q["scope"]
	}
	var archives []logArchive
	for _, app := range apps {
		if !validApp.MatchString(app) {
			http.Error(w, "invalid application scope", 400)
			return
		}
		root := filepath.Join(s.Dir, app)
		entries, err := os.ReadDir(root)
		if err != nil && !os.IsNotExist(err) {
			http.Error(w, "could not read logs", 500)
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() || !validID.MatchString(entry.Name()) {
				continue
			}
			dir := filepath.Join(root, entry.Name())
			if info, err := os.Stat(filepath.Join(dir, "cursor")); err == nil {
				cursor, err := readCursor(dir)
				if err != nil {
					http.Error(w, "could not read log cursor", 500)
					return
				}
				if from > 0 && cursor.IndexedFromStart && cursor.FirstTime > 0 && (cursor.LastTime < from || cursor.FirstTime >= to) {
					continue
				}
				archives = append(archives, logArchive{app: app, name: entry.Name(), modified: info.ModTime().Unix(), cursor: cursor})
			}
		}
	}
	if !topology && s.Index != nil && level == "" && q.Get("mode") != "raw" {
		if result, ready, err := s.Index.search(ctx, s.Dir, archives, field, value, query, from, to, limit); ready && err == nil {
			respond(w, result)
			return
		}
	}
	sort.SliceStable(archives, func(i, j int) bool {
		distance := func(a logArchive) int64 {
			if from == 0 {
				return -a.modified
			}
			if a.cursor.IndexedFromStart && a.cursor.FirstTime > 0 {
				return 0
			}
			if a.modified >= to {
				return a.modified - to
			}
			if a.modified < from {
				return from - a.modified
			}
			return 0
		}
		left, right := distance(archives[i]), distance(archives[j])
		if left == right {
			return archives[i].modified > archives[j].modified
		}
		return left < right
	})
	result := RecentResult{Events: []RecentEvent{}}
	if len(archives) > 32 {
		result.Partial = true
		archives = archives[:32]
	}
	calls := map[[2]string]*CallEdge{}
	var bytesScanned int64
	budgetHit := false
	for _, archive := range archives {
		if ctx.Err() != nil || budgetHit {
			result.Partial = true
			break
		}
		dir := filepath.Join(s.Dir, archive.app, archive.name)
		cursor := archive.cursor
		bounds := readArchiveRanges(dir, cursor.RangeBytes)
		found := 0
		allow := func(offset, size int64) (bool, bool) {
			if ctx.Err() != nil {
				budgetHit = true
				return false, true
			}
			if indexed, ok := bounds[offset]; ok && from > 0 && indexed[0] > 0 && (indexed[1] < from || indexed[0] >= to) {
				return true, false
			}
			if bytesScanned+size > 64<<20 {
				budgetHit = true
				return false, true
			}
			bytesScanned += size
			return false, false
		}
		partial, err := log.RecentArchiveWithPositions(filepath.Join(dir, "logs.gz"), cursor.Block, max(128, limit), allow, func(offset int64, row int, line string, render func(func(log.ViewField)) string) bool {
			if ctx.Err() != nil {
				budgetHit = true
				return false
			}
			if query != "" && !strings.Contains(strings.ToLower(line), query) {
				return true
			}
			event, fields := parseEventFields(line)
			if field != "" && !matchesLogField(fields, field, value) {
				return true
			}
			if from > 0 && (event.Time < from || event.Time >= to) {
				return true
			}
			if topology {
				addCall(calls, archive.app, event, fields, to-topologyRateWindow, false)
				return true
			}
			event.Line = recentPreview(event.Line)
			if level != "" && level != event.Level {
				return true
			}
			result.Events = append(result.Events, makeRecentEvent(recordID(archive.app, archive.name, offset, row), archive.app, event, render))
			found++
			return found < limit
		})
		if err != nil {
			http.Error(w, "could not decode logs", 500)
			return
		}
		result.Partial = result.Partial || partial || budgetHit
		sortRecentLogs(&result, limit)
	}
	if topology {
		s.appendTopologyHistory(calls, apps, to)
		result := CallTopology{Partial: result.Partial, Edges: make([]*CallEdge, 0, len(calls))}
		for _, edge := range calls {
			result.Edges = append(result.Edges, edge)
		}
		respond(w, result)
		return
	}
	respond(w, result)
}

func (c Client) Recent(ctx context.Context, app, level, search string, limit int) (RecentResult, error) {
	return c.RecentRange(ctx, app, level, search, limit, 0, 0)
}

func (c Client) RecentRange(ctx context.Context, app, level, search string, limit int, from, to int64) (RecentResult, error) {
	return c.RecentRangeField(ctx, app, level, search, limit, from, to, "", "")
}
func (c Client) RecentRangeField(ctx context.Context, app, level, search string, limit int, from, to int64, field, value string) (RecentResult, error) {
	return c.RecentScoped(ctx, app, level, search, limit, from, to, field, value, nil)
}

func (c Client) RecentScoped(ctx context.Context, app, level, search string, limit int, from, to int64, field, value string, scope []string, raw ...bool) (RecentResult, error) {
	q := url.Values{"scope": scope, "app": {app}, "level": {level}, "q": {search}, "limit": {cast.String(limit)}, "from": {cast.String(from)}, "to": {cast.String(to)}, "field": {field}, "value": {value}}
	if len(raw) > 0 && raw[0] {
		q.Set("mode", "raw")
	}
	var result RecentResult
	err := c.call(ctx, http.MethodGet, "/recent?"+q.Encode(), nil, nil, &result)
	return result, err
}

type Summary struct {
	Apps []string
}

func (s *Server) summary(w http.ResponseWriter) {
	result := Summary{Apps: []string{}}
	apps, err := os.ReadDir(s.Dir)
	if err != nil && !os.IsNotExist(err) {
		http.Error(w, "could not list collected applications", 500)
		return
	}
	for _, app := range apps {
		if !app.IsDir() || !validApp.MatchString(app.Name()) {
			continue
		}
		root := filepath.Join(s.Dir, app.Name())
		archives, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, archive := range archives {
			if !archive.IsDir() || !validID.MatchString(archive.Name()) {
				continue
			}
			cursor, err := readCursor(filepath.Join(root, archive.Name()))
			if err == nil && cursor.Block > 0 {
				result.Apps = append(result.Apps, app.Name())
				break
			}
		}
	}
	respond(w, result)
}

func (c Client) Summary(ctx context.Context) (Summary, error) {
	var result Summary
	err := c.call(ctx, http.MethodGet, "/summary", nil, nil, &result)
	return result, err
}

// Bound both previews, including multibyte text at the cutoff.
func recentPreview(value string) string {
	const limit = 2048
	if len(value) <= limit {
		return value
	}
	end := limit
	for !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + "…"
}

func ValidRecentRange(from, to int64) bool {
	return (from == 0 && to == 0) || (from > 0 && to > from && to-from <= 26*3600)
}

func readArchiveRanges(dir string, size int64) map[int64][2]int64 {
	if size <= 0 || size%24 != 0 {
		return nil
	}
	fp, err := os.Open(filepath.Join(dir, "ranges"))
	if err != nil {
		return nil
	}
	defer fp.Close()
	start := max(int64(0), size-24*32768)
	data, err := io.ReadAll(io.NewSectionReader(fp, start, size-start))
	if err != nil || int64(len(data)) != size-start {
		return nil
	}
	result := make(map[int64][2]int64, len(data)/24)
	for ; len(data) >= 24; data = data[24:] {
		result[int64(binary.LittleEndian.Uint64(data))] = [2]int64{int64(binary.LittleEndian.Uint64(data[8:])), int64(binary.LittleEndian.Uint64(data[16:]))}
	}
	return result
}

func ValidLogFieldFilter(field, value string) bool {
	return (field == "" && value == "") || (field != "" && log.CorrelationField(field) == field && len(value) > 0 && len(value) <= 256 && strings.IndexFunc(value, func(r rune) bool { return r < 32 || r == 127 }) < 0)
}

func matchesLogField(fields map[string]any, field, value string) bool {
	for name, val := range fields {
		if log.CorrelationField(name) == field && cast.String(val) == value {
			return true
		}
	}
	return false
}

// Browser string offsets are UTF-16 code units. Only expose complete values.
func visibleLogFields(rendered, preview string, fields []log.ViewField) []log.ViewField {
	var visible []log.ViewField
	size := len(rendered)
	if rendered != preview {
		size = len(strings.TrimSuffix(preview, "…"))
	}
	offset := func(text string) int {
		count := 0
		for _, r := range text {
			count++
			if r > 0xffff {
				count++
			}
		}
		return count
	}
	for _, field := range fields {
		if field.End > size || field.Start == field.End {
			continue
		}
		field.Start, field.End = offset(rendered[:field.Start]), offset(rendered[:field.End])
		visible = append(visible, field)
	}
	return visible
}

func recordID(app, stream string, offset int64, row int) string {
	return app + "/" + stream + "/" + cast.String(offset) + "/" + cast.String(row)
}

func makeRecentEvent(id, app string, event Event, render func(func(log.ViewField)) string) RecentEvent {
	var links []log.ViewField
	rendered := render(func(field log.ViewField) { links = append(links, field) })
	preview := recentPreview(rendered)
	return RecentEvent{ID: id, App: app, Time: event.Time, Level: event.Level, Line: recentPreview(event.Line), Formatted: preview, Fields: visibleLogFields(rendered, preview, links)}
}
func sortRecentLogs(result *RecentResult, limit int) {
	sort.SliceStable(result.Events, func(i, j int) bool { return result.Events[i].Time > result.Events[j].Time })
	if len(result.Events) > limit {
		result.Events = result.Events[:limit]
	}
}
