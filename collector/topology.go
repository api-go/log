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
)

type CallFailure struct {
	Time    int64
	TraceID string
	Path    string
	Error   string
	Status  int
}

type CallEdge struct {
	From              string
	To                string
	Success           int
	Canceled          int
	Failed            int
	FirstFailure      int64
	LastFailure       int64
	LastFailureDetail *CallFailure
	Failures          []CallFailure
	LastAt            int64
	LastOK            bool
	RequestsPerSecond float64
	seconds           map[int64]int
	buckets           map[int64]callBucket
}

type CallTopology struct {
	Partial bool
	Edges   []*CallEdge
}

type callBucket struct{ success, failed, canceled int }

func addCall(edges map[[2]string]*CallEdge, app string, event Event, fields map[string]any, recentFrom int64, trackWindow bool) {
	if !strings.EqualFold(cast.String(fields["LogType"]), "call") {
		return
	}
	target := cast.String(fields["Target"])
	if !validApp.MatchString(target) || target == app {
		return
	}
	status := cast.Int(fields["Status"])
	message := cast.String(fields["Error"])
	// Older callers only recorded the error text. Never mask HTTP failures.
	canceled := status < 400 && (cast.Bool(fields["Canceled"]) || message == context.Canceled.Error())
	if status == 0 && message == "" && !canceled {
		return
	}
	key := [2]string{app, target}
	edge := edges[key]
	if edge == nil {
		edge = &CallEdge{From: app, To: target}
		edges[key] = edge
	}
	ok := status < 400 && message == ""
	at := cast.Int64(fields["LogTime"])
	if at <= 0 {
		at = event.Time * int64(time.Second)
	}
	if !canceled && at >= edge.LastAt {
		edge.LastAt, edge.LastOK = at, ok
	}
	if event.Time >= recentFrom {
		if edge.seconds == nil {
			edge.seconds = make(map[int64]int)
		}
		edge.seconds[event.Time]++
	}
	if trackWindow && event.Time >= recentFrom-(topologyWindow-topologyRateWindow) && event.Time <= recentFrom+topologyRateWindow-1 {
		if edge.buckets == nil {
			edge.buckets = make(map[int64]callBucket)
		}
		bucket := edge.buckets[event.Time]
		if canceled {
			bucket.canceled++
		} else if ok {
			bucket.success++
		} else {
			bucket.failed++
		}
		edge.buckets[event.Time] = bucket
	}
	if canceled {
		edge.Canceled++
		return
	}
	if ok {
		edge.Success++
		return
	}
	edge.Failed++
	if edge.FirstFailure == 0 || event.Time < edge.FirstFailure {
		edge.FirstFailure = event.Time
	}

	failure := CallFailure{Time: event.Time, TraceID: cast.String(fields["TraceId"]), Status: status,
		Path: recentPreview(cast.String(fields["Path"])), Error: recentPreview(message)}
	if event.Time >= edge.LastFailure {
		edge.LastFailure, edge.LastFailureDetail = event.Time, &failure
	}
	edge.Failures = append(edge.Failures, failure)
	sort.SliceStable(edge.Failures, func(i, j int) bool { return edge.Failures[i].Time > edge.Failures[j].Time })
	if len(edge.Failures) > 5 {
		edge.Failures = edge.Failures[:5]
	}
}

func (c Client) CallTopology(ctx context.Context, scope []string, from, to int64) (CallTopology, error) {
	q := url.Values{"scope": scope, "limit": {cast.String(MaxRecentLogs)}, "from": {cast.String(from)}, "to": {cast.String(to)}}
	var result CallTopology
	err := c.call(ctx, http.MethodGet, "/topology?"+q.Encode(), nil, nil, &result)
	return result, err
}

const topologyRateWindow = 30
const maxTopologyEdges = 8192

func (s *Server) loadTopologyLocked() {
	if s.topology != nil {
		return
	}
	s.topologySince = time.Now()
	s.topology = make(map[[2]string]*CallEdge)
	file, err := os.Stat(filepath.Join(s.Dir, "call-topology.json"))
	if err != nil || file.Size() > 32<<20 {
		return
	}
	raw, err := os.ReadFile(filepath.Join(s.Dir, "call-topology.json"))
	if err != nil {
		return
	}
	edges, err := cast.FromJSON[[]CallEdge](raw)
	if err != nil || len(edges) > maxTopologyEdges {
		return
	}
	for _, edge := range edges {
		// Old snapshots retained only the last failure. An earlier outcome
		// cannot be inferred when that failure was a cancellation.
		if f := edge.LastFailureDetail; f != nil && f.Status < 400 && f.Error == context.Canceled.Error() {
			if !edge.LastOK && edge.LastAt/int64(time.Second) == f.Time {
				edge.LastAt = 0
			}
			edge.LastFailure, edge.LastFailureDetail = 0, nil
		}
		if validApp.MatchString(edge.From) && validApp.MatchString(edge.To) {
			s.topology[[2]string{edge.From, edge.To}] = &edge
		}
	}
}

func (s *Server) recordTopology(edges map[[2]string]*CallEdge, now time.Time) {
	if len(edges) == 0 {
		return
	}
	s.topologyMu.Lock()
	defer s.topologyMu.Unlock()
	s.loadTopologyLocked()
	start := now.Unix() - topologyRateWindow + 1
	checkpoint := false
	for key, delta := range edges {
		edge := s.topology[key]
		if edge == nil {
			if len(s.topology) >= maxTopologyEdges {
				continue
			}
			edge = &CallEdge{From: delta.From, To: delta.To}
			s.topology[key] = edge
		}
		if delta.LastAt >= edge.LastAt && delta.LastAt <= now.Add(time.Minute).UnixNano() {
			checkpoint = checkpoint || edge.LastOK != delta.LastOK
			edge.LastAt, edge.LastOK = delta.LastAt, delta.LastOK
		}
		if delta.LastFailure > 0 && delta.LastFailure <= now.Add(time.Minute).Unix() && delta.LastFailure >= edge.LastFailure {
			checkpoint = checkpoint || edge.LastFailureDetail == nil
			edge.LastFailure, edge.LastFailureDetail = delta.LastFailure, delta.LastFailureDetail
		}
		if edge.buckets == nil {
			edge.buckets = make(map[int64]callBucket)
		}
		for second := range edge.buckets {
			if second <= now.Unix()-topologyWindow {
				delete(edge.buckets, second)
			}
		}
		for second, deltaBucket := range delta.buckets {
			bucket := edge.buckets[second]
			bucket.success += deltaBucket.success
			bucket.failed += deltaBucket.failed
			bucket.canceled += deltaBucket.canceled
			edge.buckets[second] = bucket
		}
		edge.Failures = append(edge.Failures, delta.Failures...)
		sort.SliceStable(edge.Failures, func(i, j int) bool { return edge.Failures[i].Time > edge.Failures[j].Time })
		if len(edge.Failures) > 5 {
			edge.Failures = edge.Failures[:5]
		}
		if edge.seconds == nil {
			edge.seconds = make(map[int64]int)
		}
		for second := range edge.seconds {
			if second < start {
				delete(edge.seconds, second)
			}
		}
		for second, count := range delta.seconds {
			if second >= start && second <= now.Unix() {
				edge.seconds[second] += count
			}
		}
	}
	if checkpoint || now.Sub(s.topologySaved) >= time.Minute {
		records := make([]CallEdge, 0, len(s.topology))
		for _, edge := range s.topology {
			records = append(records, *edge)
		}
		if writeAtomic(filepath.Join(s.Dir, "call-topology.json"), records) == nil {
			s.topologySaved = now
		}
	}
}

func topologyRate(seconds map[int64]int, to int64) float64 {
	count := 0
	for second, n := range seconds {
		if second >= to-topologyRateWindow && second < to {
			count += n
		}
	}
	return float64(count) / topologyRateWindow
}

func (s *Server) appendTopologyHistory(edges map[[2]string]*CallEdge, apps []string, to int64) {
	for _, edge := range edges {
		edge.RequestsPerSecond = topologyRate(edge.seconds, to)
	}
	s.topologyMu.Lock()
	defer s.topologyMu.Unlock()
	s.loadTopologyLocked()
	allowed := make(map[string]bool, len(apps))
	for _, app := range apps {
		allowed[app] = true
	}
	for key, known := range s.topology {
		if !allowed[key[0]] {
			continue
		}
		edge := edges[key]
		if edge == nil {
			edge = &CallEdge{From: known.From, To: known.To}
			edges[key] = edge
		}
		if known.LastAt > edge.LastAt && known.LastAt < to*int64(time.Second) {
			edge.LastAt, edge.LastOK = known.LastAt, known.LastOK
		}
		if known.LastFailure < to && (known.LastFailure > edge.LastFailure || (known.LastFailure == edge.LastFailure && edge.LastFailureDetail == nil)) {
			edge.LastFailure, edge.LastFailureDetail = known.LastFailure, known.LastFailureDetail
		}
		edge.RequestsPerSecond = max(edge.RequestsPerSecond, topologyRate(known.seconds, to))
	}
}
