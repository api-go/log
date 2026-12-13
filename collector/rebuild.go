package collector

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/api-go/cast"
	"github.com/api-go/log"
)

type RebuildStatus struct {
	From  int64
	To    int64
	State string
}

func (s *Server) rebuild(w http.ResponseWriter, r *http.Request) {
	d := s.Index
	if d == nil || d.policy.Mode == "off" {
		http.Error(w, "search index disabled", http.StatusConflict)
		return
	}
	d.jobMu.Lock()
	defer d.jobMu.Unlock()
	if r.Method == http.MethodPost {
		from, to := cast.Int64(r.URL.Query().Get("from")), cast.Int64(r.URL.Query().Get("to"))
		if !ValidRecentRange(from, to) || from <= 0 || to-from < 22*3600 || from > time.Now().Unix() {
			http.Error(w, "invalid local day", http.StatusBadRequest)
			return
		}
		if d.job.State == "running" {
			http.Error(w, "index rebuild already running", http.StatusConflict)
			return
		}
		d.job = RebuildStatus{From: from, To: to, State: "running"}
		d.wake <- struct{}{}
	}
	respond(w, d.job)
}

func (d *DailyIndex) runRebuild(ctx context.Context) {
	d.jobMu.Lock()
	job := d.job
	d.jobMu.Unlock()
	err := d.rebuildDays(ctx, job.From, job.To)
	d.jobMu.Lock()
	defer d.jobMu.Unlock()
	d.job.State = "completed"
	if err != nil {
		d.job.State = "failed"
	}
}

func (d *DailyIndex) rebuildDays(ctx context.Context, from, to int64) error {
	start := localMidnight(from)
	end := localMidnight(to-1).AddDate(0, 0, 1)
	temp, err := os.MkdirTemp(d.root, ".rebuild-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	staging := NewDailyIndex(temp, d.policy)
	defer staging.Close()
	days := map[string]bool{}
	for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
		name := indexDay(day.Unix())
		days[name] = true
		if _, err := staging.day(name, true); err != nil {
			return err
		}
	}
	apps, err := os.ReadDir(d.root)
	if err != nil {
		return err
	}
	batches := dailyBatches{}
	fields := indexCSV(strings.ToLower(d.policy.Fields))
	for _, app := range apps {
		name := app.Name()
		if !app.IsDir() || !validApp.MatchString(name) || !d.policy.enabled(name) {
			continue
		}
		archives, err := os.ReadDir(filepath.Join(d.root, name))
		if err != nil {
			return err
		}
		for _, archive := range archives {
			if !archive.IsDir() || !validID.MatchString(archive.Name()) {
				continue
			}
			root := filepath.Join(d.root, name, archive.Name())
			cursor, err := readCursor(root)
			if err != nil {
				return err
			}
			if cursor.IndexedFromStart && cursor.FirstTime > 0 &&
				(cursor.LastTime < start.Unix() || cursor.FirstTime >= end.Unix()) {
				continue
			}
			if err := staging.indexArchive(ctx, batches, fields, days, name, archive.Name(), root, cursor, start.Unix(), end.Unix()); err != nil {
				return err
			}
		}
	}
	if err := batches.flush(); err != nil {
		return err
	}
	if err := staging.Close(); err != nil {
		return err
	}
	d.access.Lock()
	defer d.access.Unlock()
	for day := range days {
		if err := d.replaceDay(staging.indexDirectory(), day); err != nil {
			return err
		}
	}
	return nil
}

func (d *DailyIndex) indexArchive(ctx context.Context, batches dailyBatches, fields []string, days map[string]bool,
	app, stream, root string, cursor Cursor, from, to int64) error {
	if cursor.Block == 0 {
		return nil
	}
	var bounds map[int64][2]int64
	if days != nil {
		bounds = readArchiveRanges(root, cursor.RangeBytes)
	}
	var recordErr error
	records := 0
	partial, err := log.RecentArchiveWithPositions(filepath.Join(root, "logs.gz"), cursor.Block, math.MaxInt,
		func(offset, _ int64) (bool, bool) {
			if ctx.Err() != nil {
				return false, true
			}
			window, ok := bounds[offset]
			return ok && window[0] > 0 && (window[1] < from || window[0] >= to), false
		},
		func(offset int64, row int, line string, _ func(func(log.ViewField)) string) bool {
			recordErr = d.indexRecord(batches, fields, days, app, stream, offset, row, line)
			if recordErr != nil {
				return false
			}
			records++
			if records == 1000 {
				recordErr = batches.flush()
				records = 0
			}
			return recordErr == nil && ctx.Err() == nil
		})
	if err := errors.Join(err, recordErr, ctx.Err()); err != nil {
		return err
	}
	if partial {
		return errors.New("archive scan exceeded index limits")
	}
	return batches.flush()
}

func (d *DailyIndex) replaceDay(temp, day string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if idx := d.days[day]; idx != nil {
		delete(d.days, day)
		if err := idx.Close(); err != nil {
			return err
		}
	}
	dir := d.indexDirectory()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	target := filepath.Join(dir, day+".bleve")
	old := target + ".previous"
	// Recover an interrupted swap before replacing that partition again.
	if _, err := os.Stat(target); os.IsNotExist(err) {
		if err := os.Rename(old, target); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.RemoveAll(old); err != nil {
		return err
	}
	if err := os.Rename(target, old); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(filepath.Join(temp, day+".bleve"), target); err != nil {
		_ = os.Rename(old, target)
		return err
	}
	return os.RemoveAll(old)
}

func (c Client) Rebuild(ctx context.Context, from, to int64) (RebuildStatus, error) {
	path, method := "/rebuild", http.MethodGet
	if from != 0 {
		method = http.MethodPost
		q := url.Values{"from": {cast.String(from)}, "to": {cast.String(to)}}
		path += "?" + q.Encode()
	}
	var status RebuildStatus
	err := c.call(ctx, method, path, nil, nil, &status)
	return status, err
}
