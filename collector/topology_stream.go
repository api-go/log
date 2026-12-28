package collector

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"time"

	"github.com/api-go/cast"
)

const topologyWindow = 300

func (c Client) StreamTopology(ctx context.Context, apps []string) (*http.Response, error) {
	return c.openStream(ctx, "/topology-stream", url.Values{"scope": apps}, "")
}

func (s *Server) liveTopology(now time.Time) CallTopology {
	s.topologyMu.Lock()
	defer s.topologyMu.Unlock()
	s.loadTopologyLocked()
	second := now.Unix()
	if s.topologySnapshotAt == second {
		return s.topologySnapshot
	}
	start := second - topologyWindow + 1
	result := CallTopology{Partial: start <= s.topologySince.Unix(), Edges: make([]*CallEdge, 0)}
	for _, known := range s.topology {
		edge := &CallEdge{From: known.From, To: known.To, LastAt: known.LastAt, LastOK: known.LastOK,
			LastFailure: known.LastFailure, LastFailureDetail: known.LastFailureDetail}
		for second, bucket := range known.buckets {
			if second < start {
				continue
			}
			edge.Success += bucket.success
			edge.Failed += bucket.failed
			edge.Canceled += bucket.canceled
			if bucket.failed > 0 && (edge.FirstFailure == 0 || second < edge.FirstFailure) {
				edge.FirstFailure = second
			}
		}
		for _, failure := range known.Failures {
			if failure.Time >= start {
				edge.Failures = append(edge.Failures, failure)
			}
		}
		edge.RequestsPerSecond = topologyRate(known.seconds, now.Unix()+1)
		result.Edges = append(result.Edges, edge)
	}
	sort.Slice(result.Edges, func(i, j int) bool {
		a, b := result.Edges[i], result.Edges[j]
		if a.From == b.From {
			return a.To < b.To
		}
		return a.From < b.From
	})
	s.topologySnapshotAt, s.topologySnapshot = second, result
	return result
}

// LatestTopology reads the same five-minute snapshot as StreamTopology.
// Include bounds so older servers can still answer from their archives.
func (c Client) LatestTopology(ctx context.Context, apps []string) (CallTopology, error) {
	end := time.Now().Unix() + 1
	q := url.Values{"scope": apps, "live": {"1"}, "from": {cast.String(end - topologyWindow)}, "to": {cast.String(end)}, "limit": {cast.String(MaxRecentLogs)}}
	var result CallTopology
	err := c.call(ctx, http.MethodGet, "/topology?"+q.Encode(), nil, nil, &result)
	return result, err
}

func (s *Server) scopedTopology(now time.Time, apps map[string]bool) CallTopology {
	snapshot := s.liveTopology(now)
	scoped := CallTopology{Partial: snapshot.Partial, Edges: make([]*CallEdge, 0)}
	for _, edge := range snapshot.Edges {
		if apps[edge.From] {
			scoped.Edges = append(scoped.Edges, edge)
		}
	}
	return scoped
}

func (s *Server) streamTopology(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query()["scope"]
	if len(scope) == 0 || len(scope) > 1000 {
		http.Error(w, "invalid application scope", 400)
		return
	}
	apps := make(map[string]bool, len(scope))
	for _, app := range scope {
		if !validApp.MatchString(app) {
			http.Error(w, "invalid application scope", 400)
			return
		}
		apps[app] = true
	}
	if r.URL.Path == "/topology" {
		respond(w, s.scopedTopology(time.Now(), apps))
		return
	}
	s.topologyMu.Lock()
	if s.topologyStreams == nil {
		s.topologyStreams = make(chan struct{}, tailStreamLimit)
	}
	streams := s.topologyStreams
	s.topologyMu.Unlock()
	select {
	case streams <- struct{}{}:
		defer func() { <-streams }()
	default:
		http.Error(w, "topology stream limit reached", 429)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var previous []byte
	lastWrite := time.Time{}
	for {
		now := time.Now()
		scoped := s.scopedTopology(now, apps)
		data, err := cast.ToJSONBytes(scoped)
		if err != nil {
			return
		}
		if !bytes.Equal(data, previous) || now.Sub(lastWrite) >= 15*time.Second {
			_ = controller.SetWriteDeadline(now.Add(25 * time.Second))
			if bytes.Equal(data, previous) {
				_, err = fmt.Fprint(w, ": heartbeat\n\n")
			} else {
				_, err = fmt.Fprintf(w, "event: topology\ndata: %s\n\n", data)
			}
			if err != nil || controller.Flush() != nil {
				return
			}
			previous, lastWrite = data, now
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}
