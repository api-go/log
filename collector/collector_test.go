package collector_test

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/file"
	"github.com/api-go/log"
	"github.com/api-go/log/collector"
	"github.com/api-go/safe"
)

type dropAck struct {
	lost bool
}

func (t *dropAck) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err == nil && req.Method == http.MethodPut && resp.StatusCode == http.StatusOK && !t.lost {
		t.lost = true
		_ = resp.Body.Close()
		return nil, errors.New("acknowledgment lost")
	}
	return resp, err
}

func TestCollectorResumesAfterLostAcknowledgment(t *testing.T) {
	ctx := context.Background()
	conf := log.Config{File: filepath.Join(t.TempDir(), "service.log")}
	logger := log.NewLogger(conf)
	logger.Info("normal request")
	logger.Warning("slow request", "token", "sensitive-test-value", "SessionId", "session-demo-10")
	logger.Error("failed request", "SessionId", "session-demo-100")
	archive, err := log.LogPath(conf, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	writer := safe.NewSafeBufAndErase([]byte("write test token"))
	reader := safe.NewSafeBufAndErase([]byte("read test token"))
	defer writer.Close()
	defer reader.Close()
	dir := t.TempDir()
	server := httptest.NewServer(&collector.Server{Dir: dir, WriteToken: writer, ReadToken: reader})
	appToken := collector.WriteCredential(writer, "demo")
	defer appToken.Close()
	sender := collector.Client{URL: server.URL, Token: appToken, HTTP: &http.Client{Transport: &dropAck{}}}
	if err := sender.SendFile(ctx, "demo", archive, 20); err == nil {
		t.Fatal("expected a lost acknowledgement")
	}
	server.Close()
	logger.Warning("warning after reconnect")
	server = httptest.NewServer(&collector.Server{Dir: dir, WriteToken: writer, ReadToken: reader})
	defer server.Close()
	sender.URL = server.URL
	if err := sender.SendFile(ctx, "demo", archive, 20); err != nil {
		t.Fatal(err)
	}
	if err := sender.SendFile(ctx, "other", archive, 20); err == nil {
		t.Fatal("write token accepted for a different application")
	}
	now := time.Now().Unix()
	if _, err := sender.Events(ctx, "demo", now-60, now+60, 60, 10); err == nil {
		t.Fatal("write token could query logs")
	}
	client := collector.Client{URL: server.URL, Token: reader}
	result, err := client.Events(ctx, "demo", now-60, now+60, 60, 10)
	if err != nil {
		t.Fatal(err)
	}
	var warnings, failures int
	for _, bucket := range result.Buckets {
		warnings += bucket.Warning
		failures += bucket.Error
	}
	for _, event := range result.Events {
		if strings.Contains(event.Line, "sensitive-test-value") {
			t.Fatal("collector indexed a sensitive value")
		}
	}
	start := now / 60 * 60
	counts, err := client.Events(ctx, "demo", start-60, start+60, 60, 0)
	if err != nil {
		t.Fatal(err)
	}
	var total int
	for _, bucket := range counts.Buckets {
		total += bucket.Warning + bucket.Error
	}
	if total != 3 || len(counts.Events) != 0 {
		t.Fatalf("unexpected counts-only response: %+v", counts)
	}
	latest, err := client.Recent(ctx, "demo", "", "normal", 10)
	if err != nil || len(latest.Events) != 1 || !strings.Contains(latest.Events[0].Line, "normal request") {
		t.Fatalf("unexpected recent search: %+v %v", latest, err)
	}
	latest, err = client.Recent(ctx, "demo", "warning", "", collector.MaxRecentLogs)
	if err != nil || len(latest.Events) != 2 || !strings.Contains(latest.Events[0].Formatted, "\x1b[") {
		t.Fatalf("unexpected warning filter: %+v %v", latest, err)
	}

	dated, err := client.RecentRange(ctx, "demo", "", "", 100, now-60, now+60)
	if err != nil || len(dated.Events) != 4 {
		t.Fatalf("current window: %+v %v", dated, err)
	}
	dated, err = client.RecentRange(ctx, "demo", "", "", 100, now-3600, now-1800)
	if err != nil || len(dated.Events) != 0 {
		t.Fatalf("past window: %+v %v", dated, err)
	}

	filtered, err := client.RecentRangeField(ctx, "demo", "", "", 100, now-60, now+60, "sessionid", "session-demo-10")
	if err != nil || len(filtered.Events) != 1 || filtered.Events[0].Level != "warning" {
		t.Fatalf("exact field match: %+v %v", filtered, err)
	}
	for _, field := range filtered.Events[0].Fields {
		if field.Field == "sessionid" && field.Value == "session-demo-10" {
			if field.Start >= field.End {
				t.Fatal("invalid display offset")
			}
			break
		}
	}
	if len(filtered.Events[0].Fields) < 2 {
		t.Fatalf("missing trace or session field links: %+v", filtered.Events[0].Fields)
	}

	if warnings != 2 || failures != 1 || len(result.Events) != 3 {
		t.Fatalf("unexpected event counts: %+v", result)
	}
}

func TestDailyIndexSearchesAcrossAuthorizedApplications(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	idx := collector.NewDailyIndex(dir, collector.IndexPolicy{Fields: "info,path,request"})
	defer idx.Close()
	writer := safe.NewSafeBufAndErase([]byte("index writer"))
	defer writer.Close()
	reader := safe.NewSafeBufAndErase([]byte("index reader"))
	defer reader.Close()
	server := httptest.NewServer(&collector.Server{Dir: dir, Index: idx, WriteToken: writer, ReadToken: reader})
	defer server.Close()
	now := time.Now()
	for _, app := range []string{"frontend", "backend", "private"} {
		conf := log.Config{File: filepath.Join(t.TempDir(), "server.log")}
		logger := log.NewLogger(conf).New("shared-trace")
		logger.Info("searchable record", "internalNote", "excludedword", "SessionId", "session-example", "Path", "/rebuild-path", "Request", map[string]any{"filter": "nestedarg"})
		archive, err := log.LogPath(conf, now)
		if err != nil {
			t.Fatal(err)
		}
		token := collector.WriteCredential(writer, app)
		err = (collector.Client{URL: server.URL, Token: token}).SendFile(ctx, app, archive, 20)
		token.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	indexDone := make(chan struct{})
	go func() {
		defer close(indexDone)
		idx.Run(ctx)
	}()
	defer func() {
		cancel()
		<-indexDone
	}()
	client := collector.Client{URL: server.URL, Token: reader}
	from, to := now.Unix()-60, now.Unix()+60
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		result, err := client.RecentRange(ctx, "frontend", "", "excludedword", 10, from, to)
		if err == nil && len(result.Events) == 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("index did not apply whitelist: %+v %v", result, err)
		case <-tick.C:
		}
	}
	result, err := client.RecentScoped(ctx, "", "", "", 10, from, to, "traceid", "shared-trace", []string{"frontend", "backend"})
	apps := map[string]bool{}
	for _, event := range result.Events {
		apps[event.App] = strings.Contains(event.Line, "searchable record")
	}
	if err != nil || result.Partial || len(result.Events) != 2 || !apps["frontend"] || !apps["backend"] {
		t.Fatalf("unexpected scoped trace: %+v %v", result, err)
	}
	admin := collector.Client{URL: server.URL, Token: writer}
	start, end, err := collector.LocalDayRange(now.Format(time.DateOnly))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Rebuild(ctx, start, end); err != nil {
		t.Fatal(err)
	}
	for {
		job, err := client.Rebuild(ctx, 0, 0)
		if err != nil || job.State == "failed" {
			t.Fatalf("rebuild failed: %+v %v", job, err)
		}
		if job.State == "completed" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
	}
	found, err := client.RecentRange(ctx, "frontend", "", "rebuild-path nestedarg", 10, from, to)
	if err != nil || found.Partial || len(found.Events) != 1 {
		t.Fatalf("path and structured request search after rebuild: %+v %v", found, err)
	}
}

type topologyTestCall struct {
	Canceled bool
	log.BaseLog
	Target string
	Path   string
	Status int
	Error  string
}

func TestCallTopologyReadsCommittedCalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log.RegisterType("call", &topologyTestCall{})
	writer := safe.NewSafeBufAndErase([]byte("topology writer"))
	defer writer.Close()
	reader := safe.NewSafeBufAndErase([]byte("topology reader"))
	defer reader.Close()
	dir := t.TempDir()
	server := httptest.NewServer(&collector.Server{Dir: dir, ReadToken: reader, WriteToken: writer})
	defer server.Close()

	now := time.Now()
	conf := log.Config{File: filepath.Join(t.TempDir(), "server.log")}
	logger := log.NewLogger(conf).New("trace-topology")
	for _, status := range []int{200, 503, 200} {
		entry := &topologyTestCall{Target: "backend", Path: "/fixture", Status: status}
		logger.FillBase(&entry.BaseLog, "call")
		if status == 503 {
			entry.Error = "backend unavailable"
		}
		logger.Log(entry)
	}
	for _, message := range []string{"context canceled", "wrapped: context canceled"} {
		entry := &topologyTestCall{Target: "backend", Error: message, Canceled: message != "context canceled"}
		logger.FillBase(&entry.BaseLog, "call")
		logger.Log(entry)
	}
	archive, err := log.LogPath(conf, now)
	if err != nil {
		t.Fatal(err)
	}
	token := collector.WriteCredential(writer, "frontend")
	defer token.Close()
	if err := (collector.Client{URL: server.URL, Token: token}).SendFile(ctx, "frontend", archive, 20); err != nil {
		t.Fatal(err)
	}
	client := collector.Client{URL: server.URL, Token: reader}
	result, err := client.CallTopology(ctx, []string{"frontend"}, now.Unix()-60, now.Unix()+2)
	if err != nil || result.Partial || len(result.Edges) != 1 {
		t.Fatalf("unexpected call topology: %+v %v", result, err)
	}
	edge := result.Edges[0]
	if edge.From != "frontend" || edge.To != "backend" || edge.Success != 2 || edge.Canceled != 2 || edge.Failed != 1 || !edge.LastOK || edge.LastAt == 0 || edge.RequestsPerSecond <= 0 ||
		len(edge.Failures) != 1 || edge.Failures[0].TraceID != "trace-topology" || edge.Failures[0].Error != "backend unavailable" {
		t.Fatalf("unexpected call counts or failure details: %+v", edge)
	}
	snapshot, err := client.LatestTopology(ctx, []string{"frontend"})
	if err != nil || !snapshot.Partial || len(snapshot.Edges) != 1 || snapshot.Edges[0].Canceled != 2 || snapshot.Edges[0].Failed != 1 || snapshot.Edges[0].Success != 2 {
		t.Fatalf("live counts: %+v %v", snapshot, err)
	}
	other, err := client.LatestTopology(ctx, []string{"unrelated"})
	if err != nil || len(other.Edges) != 0 {
		t.Fatalf("scope: %+v %v", other, err)
	}
	if _, err = client.LatestTopology(ctx, nil); err == nil {
		t.Fatal("accepted empty scope")
	}
	stream, err := client.StreamTopology(ctx, []string{"frontend"})
	if err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(stream.Body)
	scanner.Scan()
	if scanner.Text() != "event: topology" || !scanner.Scan() {
		stream.Body.Close()
		t.Fatal("missing initial topology event")
	}
	live, err := cast.FromJSON[collector.CallTopology]([]byte(strings.TrimPrefix(scanner.Text(), "data: ")))
	stream.Body.Close()
	if err != nil || len(live.Edges) != 1 || live.Edges[0].Canceled != 2 || !live.Edges[0].LastOK || live.Edges[0].Success != 2 || live.Edges[0].Failed != 1 {
		t.Fatalf("unexpected live topology: %+v, %v", live, err)
	}
	restarted := httptest.NewServer(&collector.Server{Dir: dir, ReadToken: reader})
	defer restarted.Close()
	retained, err := (collector.Client{URL: restarted.URL, Token: reader}).CallTopology(ctx, []string{"frontend"}, now.Add(time.Hour).Unix(), now.Add(time.Hour+time.Minute).Unix())
	if err != nil || len(retained.Edges) != 1 || !retained.Edges[0].LastOK || retained.Edges[0].RequestsPerSecond != 0 ||
		retained.Edges[0].Failed != 0 || retained.Edges[0].LastFailureDetail == nil ||
		retained.Edges[0].LastFailureDetail.TraceID != "trace-topology" || retained.Edges[0].LastFailureDetail.Status != 503 {
		if len(retained.Edges) == 1 {
			t.Logf("retained edge: %+v", retained.Edges[0])
		}

		t.Fatalf("last result was not retained independently of traffic: %+v %v", retained, err)
	}
}

func TestLegacyCanceledTopologyCheckpoint(t *testing.T) {
	dir := t.TempDir()
	snapshot := `[{"from":"frontend","to":"backend","lastAt":10000000001,"lastFailure":10,"lastFailureDetail":{"time":10,"error":"context canceled"}}]`
	if err := file.Write(filepath.Join(dir, "call-topology.json"), snapshot); err != nil {
		t.Fatal(err)
	}
	reader := safe.NewSafeBufAndErase([]byte("topology reader"))
	defer reader.Close()
	server := httptest.NewServer(&collector.Server{Dir: dir, ReadToken: reader})
	defer server.Close()
	now := time.Now().Unix()
	result, err := (collector.Client{URL: server.URL, Token: reader}).CallTopology(context.Background(), []string{"frontend"}, now-60, now)
	if err != nil || len(result.Edges) != 1 {
		t.Fatal(result, err)
	}
	edge := result.Edges[0]
	if edge.LastAt != 0 || edge.LastFailure != 0 || edge.LastFailureDetail != nil || edge.LastOK || edge.Failed != 0 || edge.Canceled != 0 {
		t.Fatalf("stale cancellation: %+v", edge)
	}
}

func BenchmarkLogFieldFilter(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if !collector.ValidLogFieldFilter("traceid", "example-trace-123") {
			b.Fatal("valid trace filter rejected")
		}
	}
}
