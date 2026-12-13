package collector_test

import (
	"bufio"
	"context"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/log"
	"github.com/api-go/log/collector"
	"github.com/api-go/safe"
)

func TestTailResumesCommittedRecordsWithFilter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	conf := log.Config{File: filepath.Join(t.TempDir(), "service.log")}
	logger := log.NewLogger(conf)
	logger.Info("matching before subscription")
	archive, err := log.LogPath(conf, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	write := safe.NewSafeBufAndErase([]byte("writer tail test"))
	read := safe.NewSafeBufAndErase([]byte("reader tail test"))
	token := collector.WriteCredential(write, "demo")
	defer token.Close()
	defer read.Close()
	defer write.Close()
	dir := t.TempDir()
	newServer := func() *httptest.Server {
		return httptest.NewServer(&collector.Server{Dir: dir, ReadToken: read, WriteToken: write})
	}
	server := newServer()
	defer func() { server.Close() }()
	sender := collector.Client{URL: server.URL, Token: token}
	send := func() {
		t.Helper()
		if err := sender.SendFile(ctx, "demo", archive, 128); err != nil {
			t.Fatal(err)
		}
	}
	send()
	now := time.Now().Unix()
	filters := url.Values{"app": {"demo"}, "q": {"matching"}, "from": {cast.String(now - 60)}, "to": {cast.String(now + 60)}}
	tail := func(last string) (func(string) string, func()) {
		t.Helper()
		response, err := (collector.Client{URL: server.URL, Token: read}).Tail(ctx, filters, last)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(response.Body)
		return func(want string) string {
			t.Helper()
			for scanner.Scan() {
				id := strings.TrimPrefix(scanner.Text(), "id: ")
				if !scanner.Scan() {
					break
				}
				kind := strings.TrimPrefix(scanner.Text(), "event: ")
				if !scanner.Scan() {
					break
				}
				data := scanner.Text()
				if !scanner.Scan() {
					break
				}
				if kind != "logs" {
					continue
				}
				if !strings.Contains(data, want) || strings.Contains(data, "before subscription") || strings.Contains(data, "excluded record") {
					t.Fatalf("unexpected live event: %s", data)
				}
				return id
			}
			t.Fatalf("tail ended before %q (%v)", want, scanner.Err())
			return ""
		}, func() { _ = response.Body.Close() }
	}
	next, closeTail := tail("")
	defer func() { closeTail() }()
	logger.Info("excluded record")
	logger.Info("matching live")
	send()
	cursor := next("matching live")
	closeTail()
	server.Close()
	server = newServer()
	sender.URL = server.URL
	logger.Info("matching while disconnected")
	send()
	next, closeTail = tail(cursor)
	_ = next("matching while disconnected")
}
